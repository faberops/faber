package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	defaultFaberNamespace  = "faber"
	defaultProbaService    = "faber-proba"
	defaultProbaLocalPort  = 8090
	defaultProbaRemotePort = 80
	faberAPIGroupVersion   = "faberops.dev/v1beta1"
	agentSandboxGroup      = "extensions.agents.x-k8s.io"
)

// faberCRDResources lists the seven faberops.dev/v1beta1 resources the
// controller requires.
var faberCRDResources = []string{"automationruns", "automations", "connectors", "playbooks", "repositories", "targetclusters", "trustpolicies"}

// PortForwardRequest describes a service port-forward faberctl opens.
type PortForwardRequest struct {
	Kubectl    string
	Context    string
	Namespace  string
	Service    string
	LocalPort  int
	RemotePort int
}

// ConnectorSummary is the subset of GET /api/v1/connectors used by status and doctor.
type ConnectorSummary struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Type      string `json:"type"`
	Default   bool   `json:"default"`
	Ready     bool   `json:"ready"`
	Spec      struct {
		URL string `json:"url"`
	} `json:"spec"`
	Status struct {
		ResolvedHost string `json:"resolvedHost,omitempty"`
	} `json:"status"`
}

// WhoAmIResponse is the subset of GET /api/v1/whoami used by doctor.
type WhoAmIResponse struct {
	AuthMode        string   `json:"authMode"`
	Authenticated   bool     `json:"authenticated"`
	Subject         string   `json:"subject,omitempty"`
	UIEnabled       bool     `json:"uiEnabled"`
	UIReadOnly      bool     `json:"uiReadOnly"`
	WatchNamespaces []string `json:"watchNamespaces"`
}

// WhoAmI calls GET /api/v1/whoami.
func (c *Client) WhoAmI(ctx context.Context) (*WhoAmIResponse, error) {
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/whoami", nil, nil)
	if err != nil {
		return nil, err
	}
	var out WhoAmIResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode whoami response: %w", err)
	}
	return &out, nil
}

// ListConnectors calls GET /api/v1/connectors.
func (c *Client) ListConnectors(ctx context.Context) ([]ConnectorSummary, error) {
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/connectors", nil, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Items []ConnectorSummary `json:"items"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode connectors response: %w", err)
	}
	return out.Items, nil
}

// HealthCheck is one row in a status or doctor report.
type HealthCheck struct {
	Name    string     `json:"name"`
	Level   CheckLevel `json:"level"`
	Summary string     `json:"summary"`
	Hint    string     `json:"hint,omitempty"`
}

// HealthReport is the structured payload of faberctl status and doctor.
type HealthReport struct {
	Server    string        `json:"server"`
	Version   string        `json:"version,omitempty"`
	Autonomy  string        `json:"autonomy,omitempty"`
	Level     CheckLevel    `json:"level"`
	Checks    []HealthCheck `json:"checks"`
	CheckedAt time.Time     `json:"checkedAt"`
}

func (r *HealthReport) add(c HealthCheck) {
	r.Checks = append(r.Checks, c)
	levels := make([]CheckLevel, 0, len(r.Checks))
	for _, ch := range r.Checks {
		levels = append(levels, ch.Level)
	}
	r.Level = worstLevel(levels...)
}

func (r *HealthReport) check(name string) *HealthCheck {
	for i := range r.Checks {
		if r.Checks[i].Name == name {
			return &r.Checks[i]
		}
	}
	return nil
}

func (r *HealthReport) failures() int {
	n := 0
	for _, c := range r.Checks {
		if c.Level == LevelFail {
			n++
		}
	}
	return n
}

func defaultKubeClient(kubeContext string) (kubernetes.Interface, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	clientCfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{CurrentContext: kubeContext})
	restCfg, err := clientCfg.ClientConfig()
	if err != nil {
		return nil, err
	}
	restCfg.Timeout = 5 * time.Second
	return kubernetes.NewForConfig(restCfg)
}

func kubeClientFor(ctx context.Context, opts Options, kubeContext string) (kubernetes.Interface, error) {
	if opts.KubeClient != nil {
		return opts.KubeClient(ctx)
	}
	return defaultKubeClient(kubeContext)
}

const apiUnreachableHint = "check --server or FABER_SERVER, or run kubectl -n faber port-forward svc/faber 8080 and pass --server http://127.0.0.1:8080"

// ---- status ----

func runStatus(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	fs := flag.NewFlagSet("faberctl status", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)
	var (
		namespace    string
		kubeContext  string
		wait         bool
		waitDuration time.Duration
		interval     time.Duration
	)
	fs.StringVar(&namespace, "namespace", gcfg.controllerNamespace, "Namespace of the faber release for Kubernetes checks")
	fs.StringVar(&kubeContext, "context", gcfg.kubeContext, "Kubernetes context for the controller connection and checks")
	fs.BoolVar(&wait, "wait", false, "Wait until the controller is healthy and every Connector is ready")
	fs.DurationVar(&waitDuration, "wait-duration", 5*time.Minute, "Maximum time to wait with --wait")
	fs.DurationVar(&interval, "interval", 2*time.Second, "Poll interval with --wait")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)
	if fs.NArg() > 0 {
		return fmt.Errorf("status accepts no positional arguments, got %q", fs.Arg(0))
	}
	return withController(ctx, gcfg, opts, namespace, kubeContext, 0, func(client *Client) error {
		return reportStatus(ctx, client, opts, gcfg, namespace, kubeContext, wait, waitDuration, interval)
	})
}

func reportStatus(ctx context.Context, client *Client, opts Options, gcfg *globalConfig, namespace, kubeContext string, wait bool, waitDuration, interval time.Duration) error {
	report := collectStatus(ctx, client, opts, namespace, kubeContext)
	if wait {
		deadline := time.Now().Add(waitDuration)
		for !statusReady(report) {
			if time.Now().After(deadline) {
				if werr := writeHealthReport(opts, gcfg, report, "Status"); werr != nil {
					return werr
				}
				return fmt.Errorf("status: not ready after %s", waitDuration)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(interval):
			}
			report = collectStatus(ctx, client, opts, namespace, kubeContext)
		}
	}
	if err := writeHealthReport(opts, gcfg, report, "Status"); err != nil {
		return err
	}
	if n := report.failures(); n > 0 {
		return fmt.Errorf("status: %d of %d checks failing", n, len(report.Checks))
	}
	return nil
}

// statusReady is the --wait condition: no failing check and every Connector ready.
func statusReady(r *HealthReport) bool {
	if r.failures() > 0 {
		return false
	}
	if c := r.check("connectors"); c != nil && c.Level != LevelOK {
		return false
	}
	return true
}

func collectStatus(ctx context.Context, client *Client, opts Options, namespace, kubeContext string) *HealthReport {
	report := &HealthReport{Server: client.BaseURL(), Level: LevelOK, CheckedAt: time.Now().UTC(), Autonomy: "UNKNOWN"}

	health, err := client.Health(ctx)
	switch {
	case err == nil && health != nil:
		report.Version = health.Version
		report.add(HealthCheck{Name: "controller", Level: LevelOK, Summary: fmt.Sprintf("API ok, store ok, version %s", emptyDash(health.Version))})
	case health != nil:
		report.Version = health.Version
		report.add(HealthCheck{Name: "controller", Level: LevelFail, Summary: "store degraded: " + emptyDash(health.Error), Hint: "check the store volume or Postgres DSN and the controller logs: kubectl -n " + namespace + " logs deploy/faber"})
	default:
		report.add(HealthCheck{Name: "controller", Level: LevelFail, Summary: "API unreachable: " + err.Error(), Hint: apiUnreachableHint})
		return report
	}

	if kube, kerr := kubeClientFor(ctx, opts, kubeContext); kerr == nil {
		report.add(deploymentCheck(ctx, kube, namespace))
		report.add(sandboxCheck(ctx, kube))
	} else {
		report.add(HealthCheck{Name: "sandbox", Level: LevelSkip, Summary: "no Kubernetes access from this shell", Hint: "set KUBECONFIG to include replica and sandbox checks"})
	}

	if pause, _, perr := client.GetSystemPause(ctx); perr == nil {
		if pause.Paused {
			report.Autonomy = "PAUSED"
			summary := "PAUSED, every run is held"
			if pause.Actor != "" {
				summary += " by " + pause.Actor
			}
			if pause.Reason != "" {
				summary += ": " + pause.Reason
			}
			report.add(HealthCheck{Name: "autonomy", Level: LevelWarn, Summary: summary, Hint: "faberctl resume --all"})
		} else {
			report.Autonomy = "RUNNING"
			report.add(HealthCheck{Name: "autonomy", Level: LevelOK, Summary: "RUNNING"})
		}
	} else {
		report.add(HealthCheck{Name: "autonomy", Level: LevelSkip, Summary: "kill switch state unavailable: " + perr.Error()})
	}

	if conns, cerr := client.ListConnectors(ctx); cerr == nil {
		report.add(connectorCheck(conns))
	} else {
		report.add(HealthCheck{Name: "connectors", Level: LevelWarn, Summary: "list failed: " + cerr.Error()})
	}

	if autos, _, aerr := client.ListPolicies(ctx, ""); aerr == nil {
		suspended := 0
		for _, a := range autos.Items {
			if a.Spec.Suspended {
				suspended++
			}
		}
		level := LevelOK
		hint := ""
		if len(autos.Items) == 0 {
			level = LevelWarn
			hint = "install one with faberctl catalog install playbooks/cert-and-secret-watch --apply"
		}
		report.add(HealthCheck{Name: "automations", Level: level, Summary: fmt.Sprintf("%d configured, %d suspended", len(autos.Items), suspended), Hint: hint})
	} else {
		report.add(HealthCheck{Name: "automations", Level: LevelWarn, Summary: "list failed: " + aerr.Error()})
	}

	if stats, _, oerr := client.Overview(ctx); oerr == nil {
		waiting := stats.Runs30d.ByPhase["WaitingApproval"]
		summary := fmt.Sprintf("%d active, %d awaiting approval, 30d %d succeeded %d failed", stats.ActiveRuns, waiting, stats.Runs30d.ByPhase["Succeeded"], stats.Runs30d.ByPhase["Failed"])
		report.add(HealthCheck{Name: "runs", Level: LevelOK, Summary: summary})
	}
	return report
}

func connectorCheck(conns []ConnectorSummary) HealthCheck {
	if len(conns) == 0 {
		return HealthCheck{Name: "connectors", Level: LevelWarn, Summary: "none declared, runs cannot reach a model", Hint: "create an llm Connector, see kubectl explain fconn.spec"}
	}
	ready := 0
	var notReady []string
	for _, c := range conns {
		if c.Ready {
			ready++
		} else {
			notReady = append(notReady, c.Namespace+"/"+c.Name)
		}
	}
	summary := fmt.Sprintf("%d of %d ready", ready, len(conns))
	if len(notReady) == 0 {
		return HealthCheck{Name: "connectors", Level: LevelOK, Summary: summary}
	}
	sort.Strings(notReady)
	first := notReady[0]
	ns, name, _ := strings.Cut(first, "/")
	return HealthCheck{
		Name:    "connectors",
		Level:   LevelWarn,
		Summary: summary + ", not ready: " + strings.Join(notReady, ", "),
		Hint:    fmt.Sprintf("kubectl -n %s describe fconn %s", ns, name),
	}
}

func deploymentCheck(ctx context.Context, kube kubernetes.Interface, namespace string) HealthCheck {
	sel := labels.SelectorFromSet(labels.Set{"app.kubernetes.io/name": "faber"}).String()
	deps, err := kube.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return HealthCheck{Name: "replicas", Level: LevelSkip, Summary: "cannot list Deployments: " + err.Error()}
	}
	if len(deps.Items) == 0 {
		return HealthCheck{Name: "replicas", Level: LevelWarn, Summary: "no faber Deployment in namespace " + namespace, Hint: "pass --namespace for the faber release"}
	}
	var want, ready int32
	for i := range deps.Items {
		d := &deps.Items[i]
		if d.Spec.Replicas != nil {
			want += *d.Spec.Replicas
		} else {
			want++
		}
		ready += d.Status.ReadyReplicas
	}
	level := LevelOK
	hint := ""
	if ready < want {
		level = LevelFail
		hint = "kubectl -n " + namespace + " describe deploy -l app.kubernetes.io/name=faber"
	}
	return HealthCheck{Name: "replicas", Level: level, Summary: fmt.Sprintf("%d of %d controller replicas ready", ready, want), Hint: hint}
}

func sandboxCheck(ctx context.Context, kube kubernetes.Interface) HealthCheck {
	groups, err := kube.Discovery().ServerGroups()
	if err != nil {
		return HealthCheck{Name: "sandbox", Level: LevelSkip, Summary: "API discovery failed: " + err.Error()}
	}
	installed := false
	for _, g := range groups.Groups {
		if g.Name == agentSandboxGroup {
			installed = true
			break
		}
	}
	if !installed {
		return HealthCheck{Name: "sandbox", Level: LevelWarn, Summary: "agent-sandbox not installed, runs stay Tier 0 and cannot validate fixes", Hint: "helm upgrade faber --set agentSandbox.enabled=true --set sandbox.enabled=true"}
	}
	if _, rcErr := kube.NodeV1().RuntimeClasses().Get(ctx, "gvisor", metav1.GetOptions{}); rcErr != nil {
		return HealthCheck{Name: "sandbox", Level: LevelWarn, Summary: "agent-sandbox installed, RuntimeClass gvisor missing so sandboxes run on runc", Hint: "install gVisor and set sandbox.runtimeClassName=gvisor"}
	}
	return HealthCheck{Name: "sandbox", Level: LevelOK, Summary: "agent-sandbox installed, RuntimeClass gvisor"}
}

func writeHealthReport(opts Options, gcfg *globalConfig, report *HealthReport, title string) error {
	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, report)
	}
	p := newPalette(opts.Stdout, opts.EnvLookup)
	header := fmt.Sprintf("%s  %s", p.bold("Faber "+strings.ToLower(title)), report.Server)
	if report.Version != "" {
		header += "  " + p.dim(report.Version)
	}
	if err := fprintf(opts.Stdout, "%s\n\n", header); err != nil {
		return err
	}
	width := 0
	for _, c := range report.Checks {
		if len(c.Name) > width {
			width = len(c.Name)
		}
	}
	for _, c := range report.Checks {
		summary := c.Summary
		if c.Name == "autonomy" && c.Level == LevelOK {
			summary = p.green(summary)
		}
		if err := fprintf(opts.Stdout, "  %-*s  %s  %s\n", width, c.Name, p.level(c.Level), summary); err != nil {
			return err
		}
		if c.Hint != "" && c.Level != LevelOK {
			if err := fprintf(opts.Stdout, "  %-*s        %s\n", width, "", p.dim("hint: "+c.Hint)); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- doctor ----

func runDoctor(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	fs := flag.NewFlagSet("faberctl doctor", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)
	live := fs.Bool("live", false, "Check credentials using authenticated live metadata probes")
	var namespace, serviceAccount, kubeContext string
	fs.StringVar(&namespace, "namespace", gcfg.controllerNamespace, "Namespace of the faber release")
	fs.StringVar(&kubeContext, "context", gcfg.kubeContext, "Kubernetes context for the controller connection and checks")
	fs.StringVar(&serviceAccount, "service-account", "faber", "Controller ServiceAccount name for RBAC checks")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)
	if fs.NArg() > 0 {
		return fmt.Errorf("doctor accepts no positional arguments, got %q", fs.Arg(0))
	}
	return withController(ctx, gcfg, opts, namespace, kubeContext, 0, func(client *Client) error {
		report := collectDoctor(ctx, client, opts, namespace, serviceAccount, kubeContext, *live)
		if err := writeHealthReport(opts, gcfg, report, "Doctor"); err != nil {
			return err
		}
		if n := report.failures(); n > 0 {
			return fmt.Errorf("doctor: %d of %d checks failing", n, len(report.Checks))
		}
		return nil
	})
}

func collectDoctor(ctx context.Context, client *Client, opts Options, namespace, serviceAccount, kubeContext string, live bool) *HealthReport {
	report := &HealthReport{Server: client.BaseURL(), Level: LevelOK, CheckedAt: time.Now().UTC()}

	apiUp := false
	if health, err := client.Health(ctx); err == nil && health != nil {
		apiUp = true
		report.Version = health.Version
		report.add(HealthCheck{Name: "api", Level: LevelOK, Summary: "GET /api/v1/health ok"})
	} else if health != nil {
		apiUp = true
		report.add(HealthCheck{Name: "api", Level: LevelFail, Summary: "store degraded: " + emptyDash(health.Error), Hint: "kubectl -n " + namespace + " logs deploy/faber"})
	} else {
		report.add(HealthCheck{Name: "api", Level: LevelFail, Summary: "unreachable: " + err.Error(), Hint: apiUnreachableHint})
	}

	if apiUp {
		who, werr := client.WhoAmI(ctx)
		var apiErr *APIError
		switch {
		case werr == nil:
			if live && (who.AuthMode == "none" || who.AuthMode == "trusted-proxy") {
				report.add(HealthCheck{Name: "live credentials", Level: LevelSkip, Summary: "live probes require --auth-mode=oidc or --auth-mode=k8s (Helm: auth.mode)"})
				live = false
			}
			summary := "auth mode " + who.AuthMode
			if who.Authenticated && who.Subject != "" {
				summary += ", signed in as " + who.Subject
			}
			report.add(HealthCheck{Name: "auth", Level: LevelOK, Summary: summary})
		case errors.As(werr, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden):
			report.add(HealthCheck{Name: "auth", Level: LevelFail, Summary: fmt.Sprintf("API refused the request (%d)", apiErr.StatusCode), Hint: "set FABER_TOKEN or --token to a bearer token the controller accepts"})
		default:
			report.add(HealthCheck{Name: "auth", Level: LevelWarn, Summary: "whoami failed: " + werr.Error()})
		}
	}

	kube, kerr := kubeClientFor(ctx, opts, kubeContext)
	if kerr != nil {
		for _, name := range []string{"crds", "rbac", "sandbox", "egress"} {
			report.add(HealthCheck{Name: name, Level: LevelSkip, Summary: "no Kubernetes access: " + kerr.Error(), Hint: "set KUBECONFIG to a context for the faber cluster"})
		}
	} else {
		report.add(crdCheck(kube))
		report.add(rbacCheck(ctx, kube, namespace, serviceAccount))
		report.add(sandboxCheck(ctx, kube))
		report.add(egressCheck(ctx, kube, namespace))
	}

	if apiUp {
		if conns, cerr := client.ListConnectors(ctx); cerr == nil {
			check := connectorCheck(conns)
			hosts := map[string]struct{}{}
			for _, c := range conns {
				host := c.Status.ResolvedHost
				if host == "" {
					if u, perr := url.Parse(c.Spec.URL); perr == nil {
						host = u.Hostname()
					}
				}
				if host != "" {
					hosts[host] = struct{}{}
				}
			}
			check.Summary += fmt.Sprintf(", %d declared egress hosts (kubectl get fconn)", len(hosts))
			report.add(check)
			if live {
				for _, conn := range conns {
					report.add(client.probeCredential(ctx, "connectors", conn.Namespace, conn.Name))
				}
			}
		} else {
			report.add(HealthCheck{Name: "connectors", Level: doctorListFailureLevel(live), Summary: "list failed: " + cerr.Error()})
		}
		if repos, _, err := client.ListRepositories(ctx, ""); err == nil {
			notReady := 0
			for _, repo := range repos.Items {
				if !repo.Status.Ready {
					notReady++
				}
			}
			level := LevelOK
			if notReady > 0 {
				level = LevelWarn
			}
			report.add(HealthCheck{Name: "repositories", Level: level, Summary: fmt.Sprintf("%d of %d ready", len(repos.Items)-notReady, len(repos.Items))})
			if live {
				for _, repo := range repos.Items {
					report.add(client.probeCredential(ctx, "repositories", repo.Namespace, repo.Name))
				}
			}
		} else {
			report.add(HealthCheck{Name: "repositories", Level: doctorListFailureLevel(live), Summary: "list failed: " + err.Error()})
		}
	}
	return report
}

func doctorListFailureLevel(live bool) CheckLevel {
	if live {
		return LevelFail
	}
	return LevelWarn
}

func (c *Client) probeCredential(ctx context.Context, resource, ns, name string) HealthCheck {
	check := HealthCheck{Name: resource + " " + ns + "/" + name, Level: LevelFail}
	path := "/api/v1/" + resource + "/" + url.PathEscape(name) + "/probe"
	raw, err := c.doJSON(ctx, http.MethodPost, path, url.Values{"namespace": {ns}}, nil)
	if err != nil {
		check.Summary = err.Error()
		return check
	}
	var result struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		check.Summary = "invalid live probe response"
		return check
	}
	switch result.Status {
	case "ok":
		check.Level = LevelOK
	case "skipped":
		check.Level = LevelSkip
	case "fail":
	default:
		check.Summary = "unknown live probe status"
		return check
	}
	check.Summary = result.Message
	return check
}

func crdCheck(kube kubernetes.Interface) HealthCheck {
	list, err := kube.Discovery().ServerResourcesForGroupVersion(faberAPIGroupVersion)
	if err != nil && !apierrors.IsNotFound(err) {
		return HealthCheck{Name: "crds", Level: LevelSkip, Summary: "discovery failed: " + err.Error()}
	}
	have := map[string]bool{}
	if list != nil {
		for _, r := range list.APIResources {
			have[r.Name] = true
		}
	}
	var missing []string
	for _, r := range faberCRDResources {
		if !have[r] {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		return HealthCheck{
			Name:    "crds",
			Level:   LevelFail,
			Summary: fmt.Sprintf("%d of %d %s kinds installed, missing %s", len(faberCRDResources)-len(missing), len(faberCRDResources), faberAPIGroupVersion, strings.Join(missing, ", ")),
			Hint:    "kubectl apply --server-side -f charts/faber/crds/ or helm upgrade faber with the matching chart",
		}
	}
	return HealthCheck{Name: "crds", Level: LevelOK, Summary: fmt.Sprintf("%d of %d %s kinds installed", len(faberCRDResources), len(faberCRDResources), faberAPIGroupVersion)}
}

type rbacProbe struct {
	verb        string
	resource    string
	subresource string
}

func rbacCheck(ctx context.Context, kube kubernetes.Interface, namespace, serviceAccount string) HealthCheck {
	user := fmt.Sprintf("system:serviceaccount:%s:%s", namespace, serviceAccount)
	probes := []rbacProbe{
		{verb: "watch", resource: "automations"},
		{verb: "create", resource: "automationruns"},
		{verb: "patch", resource: "automationruns", subresource: "status"},
		{verb: "list", resource: "connectors"},
		{verb: "get", resource: "trustpolicies"},
	}
	var denied []string
	for _, pr := range probes {
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User: user,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace:   namespace,
				Verb:        pr.verb,
				Group:       "faberops.dev",
				Resource:    pr.resource,
				Subresource: pr.subresource,
			},
		}}
		res, err := kube.AuthorizationV1().SubjectAccessReviews().Create(ctx, sar, metav1.CreateOptions{})
		if err != nil {
			if apierrors.IsForbidden(err) {
				return HealthCheck{Name: "rbac", Level: LevelSkip, Summary: "your credentials cannot create SubjectAccessReviews", Hint: "rerun with a cluster-admin context to verify controller RBAC"}
			}
			return HealthCheck{Name: "rbac", Level: LevelSkip, Summary: "SubjectAccessReview failed: " + err.Error()}
		}
		if !res.Status.Allowed {
			target := pr.resource
			if pr.subresource != "" {
				target += "/" + pr.subresource
			}
			denied = append(denied, pr.verb+" "+target)
		}
	}
	if len(denied) > 0 {
		return HealthCheck{
			Name:    "rbac",
			Level:   LevelFail,
			Summary: user + " cannot " + strings.Join(denied, ", "),
			Hint:    "check the faber-manager-role ClusterRole binding or helm upgrade faber with rbac.create=true",
		}
	}
	return HealthCheck{Name: "rbac", Level: LevelOK, Summary: fmt.Sprintf("%s can reconcile all %d probed verbs", user, len(probes))}
}

func egressCheck(ctx context.Context, kube kubernetes.Interface, namespace string) HealthCheck {
	pols, err := kube.NetworkingV1().NetworkPolicies(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return HealthCheck{Name: "egress", Level: LevelSkip, Summary: "cannot list NetworkPolicies: " + err.Error()}
	}
	controllerLabels := labels.Set{"app.kubernetes.io/name": "faber"}
	sandboxLabels := labels.Set{"app.kubernetes.io/component": "sandbox"}
	var controllerRules int
	controllerCovered, sandboxDenied := false, false
	for i := range pols.Items {
		np := &pols.Items[i]
		sel, serr := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector)
		if serr != nil || !hasEgressPolicy(np) {
			continue
		}
		if sel.Matches(controllerLabels) {
			controllerCovered = true
			controllerRules += len(np.Spec.Egress)
		}
		if sel.Matches(sandboxLabels) && len(np.Spec.Egress) == 0 {
			sandboxDenied = true
		}
	}
	switch {
	case !controllerCovered:
		return HealthCheck{Name: "egress", Level: LevelWarn, Summary: "no NetworkPolicy restricts controller egress in " + namespace, Hint: "helm upgrade faber --set networkPolicy.enabled=true"}
	case !sandboxDenied:
		return HealthCheck{Name: "egress", Level: LevelWarn, Summary: fmt.Sprintf("controller egress limited to %d rules, no default-deny egress for sandbox pods", controllerRules), Hint: "helm upgrade faber --set networkPolicy.defaultDenyNamespace=true or add a sandbox egress: [] policy"}
	default:
		return HealthCheck{Name: "egress", Level: LevelOK, Summary: fmt.Sprintf("controller egress limited to %d rules, sandbox egress denied", controllerRules)}
	}
}

func hasEgressPolicy(np *networkingv1.NetworkPolicy) bool {
	for _, t := range np.Spec.PolicyTypes {
		if t == networkingv1.PolicyTypeEgress {
			return true
		}
	}
	return false
}

// ---- observe ----

func runObserve(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	fs := flag.NewFlagSet("faberctl observe", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)
	var (
		automation string
		namespace  string
		runID      string
		afterID    int64
		types      string
		once       bool
	)
	fs.StringVar(&automation, "automation", "", "Only show events for this Automation")
	fs.StringVar(&namespace, "namespace", "", "Only show runs in this namespace")
	fs.StringVar(&runID, "run", "", "Only show events for this run ID")
	fs.Int64Var(&afterID, "after-id", 0, "Replay persisted events after this event ID before streaming")
	fs.StringVar(&types, "type", "", "Comma-separated event type prefixes to show (for example run.waiting_approval,run.succeeded)")
	fs.BoolVar(&once, "once", false, "Exit when the stream closes instead of reconnecting")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)
	if fs.NArg() > 0 {
		return fmt.Errorf("observe accepts no positional arguments, got %q", fs.Arg(0))
	}
	if gcfg.outputErr != nil {
		return gcfg.outputErr
	}

	var prefixes []string
	for _, t := range strings.Split(types, ",") {
		if t = strings.TrimSpace(t); t != "" {
			prefixes = append(prefixes, t)
		}
	}
	p := newPalette(opts.Stdout, opts.EnvLookup)
	runNamespaces := map[string]string{}
	lastID := afterID
	backoff := time.Second

	for {
		connected := false
		serr := withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			connected = true
			handle := func(ev RunEvent) (bool, error) {
				if ev.ID > lastID {
					lastID = ev.ID
				}
				if len(prefixes) > 0 && !hasAnyPrefix(ev.Type, prefixes) {
					return false, nil
				}
				if namespace != "" && ev.RunID != "" {
					ns, ok := runNamespaces[ev.RunID]
					if !ok {
						if detail, _, gerr := client.GetRun(ctx, ev.RunID); gerr == nil && detail != nil {
							ns = detail.Run.Namespace
						}
						runNamespaces[ev.RunID] = ns
					}
					if ns != namespace {
						return false, nil
					}
				}
				backoff = time.Second
				if gcfg.jsonOutput {
					line, merr := json.Marshal(ev)
					if merr != nil {
						return false, merr
					}
					return false, fprintf(opts.Stdout, "%s\n", line)
				}
				return false, formatObserveEvent(opts.Stdout, p, ev)
			}
			q := EventStreamQuery{RunID: runID, Automation: automation, Namespace: namespace, AfterID: lastID}
			return client.StreamEvents(ctx, q.Values(), handle)
		})
		select {
		case <-ctx.Done():
			// Ctrl+C ends observe cleanly.
			return nil
		default:
		}
		var apiErr *APIError
		if errors.As(serr, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
			return serr
		}
		if once || !connected {
			return serr
		}
		reason := "stream closed"
		if serr != nil {
			reason = serr.Error()
		}
		if werr := fprintf(opts.Stderr, "%s\n", p.dim(fmt.Sprintf("observe: %s, reconnecting in %s from event %d", reason, backoff, lastID))); werr != nil {
			return werr
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < 15*time.Second {
			backoff *= 2
		}
	}
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, pfx := range prefixes {
		if strings.HasPrefix(s, pfx) {
			return true
		}
	}
	return false
}

// observeDetail extracts the trust decision, verdict digest and outcome fields
// operators scan for in a live stream.
func observeDetail(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return []string{trimmed}
	}
	str := func(v any) string {
		switch tv := v.(type) {
		case string:
			return strings.TrimSpace(tv)
		case float64:
			return strconv.FormatFloat(tv, 'f', -1, 64)
		case bool:
			return strconv.FormatBool(tv)
		}
		return ""
	}
	var parts []string
	if td, ok := m["trustDecision"].(map[string]any); ok {
		if eff := str(td["effective"]); eff != "" {
			parts = append(parts, "trust "+eff)
		}
		if why := str(td["reason"]); why != "" {
			parts = append(parts, "("+why+")")
		}
	} else if eff := str(m["trust"]); eff != "" {
		parts = append(parts, "trust "+eff)
	}
	if ev, ok := m["evidence"].(map[string]any); ok {
		if d := str(ev["verdictDigest"]); d != "" {
			parts = append(parts, "verdict "+d)
		}
	} else if d := str(m["verdictDigest"]); d != "" {
		parts = append(parts, "verdict "+d)
	}
	if summary := summarizeEventPayload(trimmed); summary != "" && summary != trimmed {
		parts = append(parts, summary)
	}
	return parts
}

func formatObserveEvent(w io.Writer, p palette, ev RunEvent) error {
	ts := time.Now().UTC()
	if !ev.CreatedAt.IsZero() {
		ts = ev.CreatedAt.UTC()
	}
	typ := fmt.Sprintf("%-22s", ev.Type)
	switch {
	case strings.HasSuffix(ev.Type, "succeeded"), strings.HasSuffix(ev.Type, "approved"), strings.HasSuffix(ev.Type, "completed"):
		typ = p.green(typ)
	case strings.HasSuffix(ev.Type, "waiting_approval"), strings.HasSuffix(ev.Type, "verifying"):
		typ = p.amber(typ)
	case strings.HasSuffix(ev.Type, "failed"), strings.HasSuffix(ev.Type, "rejected"), strings.HasSuffix(ev.Type, "cancelled"), strings.HasSuffix(ev.Type, "approval_expired"):
		typ = p.red(typ)
	}
	cols := []string{p.dim(ts.Format("15:04:05")), typ, fmt.Sprintf("%-12s", emptyDash(shortRunID(ev.RunID))), fmt.Sprintf("%-24s", emptyDash(ev.PolicyName))}
	for _, d := range observeDetail(ev.PayloadJSON) {
		if strings.HasPrefix(d, "verdict ") {
			d = p.blue(d)
		}
		cols = append(cols, d)
	}
	return fprintf(w, "%s\n", strings.TrimRight(strings.Join(cols, "  "), " "))
}

func shortRunID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// ---- proba ----

func runProba(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	fs := flag.NewFlagSet("faberctl proba", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)
	req := PortForwardRequest{}
	var open bool
	fs.StringVar(&req.Namespace, "namespace", defaultFaberNamespace, "Namespace of the Proba Service")
	fs.StringVar(&req.Service, "service", defaultProbaService, "Proba Service name")
	fs.IntVar(&req.LocalPort, "port", defaultProbaLocalPort, "Local port for the port-forward")
	fs.IntVar(&req.RemotePort, "service-port", defaultProbaRemotePort, "Proba Service port")
	fs.StringVar(&req.Kubectl, "kubectl", "kubectl", "kubectl binary used for the port-forward")
	fs.BoolVar(&open, "open", false, "Open Proba in the default browser once the port-forward is ready")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)
	if gcfg.outputErr != nil {
		return gcfg.outputErr
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("proba accepts no positional arguments, got %q", fs.Arg(0))
	}
	if req.LocalPort < 1 || req.LocalPort > 65535 || req.RemotePort < 1 || req.RemotePort > 65535 {
		return errors.New("--port and --service-port must be between 1 and 65535")
	}

	forward := opts.PortForward
	if forward == nil {
		forward = kubectlPortForward
	}
	p := newPalette(opts.Stdout, opts.EnvLookup)
	return forward(ctx, req, func(u string) error {
		if gcfg.jsonOutput {
			return writeJSON(opts.Stdout, map[string]any{"url": u, "namespace": req.Namespace, "service": req.Service})
		}
		if err := fprintf(opts.Stdout, "Proba is available at %s\n%s\n", p.bold(u), p.dim(fmt.Sprintf("Forwarding svc/%s in %s. Press Ctrl+C to stop.", req.Service, req.Namespace))); err != nil {
			return err
		}
		if open {
			opener := opts.OpenURL
			if opener == nil {
				opener = openBrowser
			}
			if oerr := opener(ctx, u); oerr != nil {
				return fprintf(opts.Stderr, "faberctl: could not open a browser (%v), open %s yourself\n", oerr, u)
			}
		}
		return nil
	})
}

func withController(ctx context.Context, cfg *globalConfig, opts Options, namespace, kubeContext string, timeout time.Duration, run func(*Client) error) error {
	if timeout <= 0 {
		timeout = cfg.timeout
	}
	useClient := func(server string) error {
		if strings.TrimSpace(server) == "" {
			return errors.New("empty Faber server URL: " + apiUnreachableHint)
		}
		client, err := NewClient(ClientConfig{
			ServerURL: server, Token: cfg.token, Timeout: timeout,
			Version: opts.Version, HTTPClient: opts.HTTPClient,
		})
		if err != nil {
			return err
		}
		return run(client)
	}
	if cfg.outputErr != nil {
		return cfg.outputErr
	}
	if cfg.serverSet {
		return useClient(cfg.server)
	}
	if namespace == "" {
		namespace = cfg.controllerNamespace
	}
	if kubeContext == "" {
		kubeContext = cfg.kubeContext
	}
	forward := opts.PortForward
	if forward == nil {
		forward = kubectlPortForward
	}
	forwardCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	connected := false
	err := forward(forwardCtx, PortForwardRequest{
		Kubectl: "kubectl", Context: kubeContext, Namespace: namespace, Service: "faber", RemotePort: 8080,
	}, func(url string) error {
		defer cancel()
		connected = true
		return useClient(url)
	})
	if err != nil {
		if !connected && ctx.Err() == nil {
			return fmt.Errorf("%w (%s)", err, apiUnreachableHint)
		}
		return err
	}
	return ctx.Err()
}

func kubectlPortForward(ctx context.Context, req PortForwardRequest, ready func(string) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var args []string
	if req.Context != "" {
		args = append(args, "--context="+req.Context)
	}
	// An empty local port lets kubectl bind an available port atomically.
	var localPort string
	if req.LocalPort != 0 {
		localPort = strconv.Itoa(req.LocalPort)
	}
	args = append(args, "-n", req.Namespace, "port-forward", "--address", "127.0.0.1",
		"svc/"+req.Service, localPort+":"+strconv.Itoa(req.RemotePort))
	// #nosec G204 -- kubectl path, context, namespace, service and ports come from the operator's own faberctl flags
	cmd := exec.CommandContext(ctx, req.Kubectl, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("read kubectl port-forward output: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s port-forward: %w", req.Kubectl, err)
	}

	listening := make(chan string, 1)
	exited := make(chan struct{})
	var waitErr error
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if addr, ok := strings.CutPrefix(scanner.Text(), "Forwarding from 127.0.0.1:"); ok {
				port, _, ok := strings.Cut(addr, " -> ")
				if p, err := strconv.Atoi(port); ok && err == nil && p > 0 && p <= 65535 {
					select {
					case listening <- "http://127.0.0.1:" + strconv.Itoa(p):
					default:
					}
				}
			}
		}
		waitErr = cmd.Wait()
		close(exited)
	}()
	defer func() {
		cancel()
		<-exited
	}()
	exitError := func() error {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		if waitErr == nil {
			waitErr = errors.New("kubectl stopped forwarding")
		}
		return fmt.Errorf("port-forward to svc/%s in %s exited: %w %s", req.Service, req.Namespace, waitErr, strings.TrimSpace(stderr.String()))
	}

	select {
	case url := <-listening:
		if err := ready(url); err != nil {
			return err
		}
	case <-exited:
		return exitError()
	case <-ctx.Done():
		return nil
	case <-time.After(20 * time.Second):
		return fmt.Errorf("port-forward to svc/%s in %s not ready after 20s", req.Service, req.Namespace)
	}
	select {
	case <-ctx.Done():
		return nil
	case <-exited:
		return exitError()
	}
}

func openBrowser(ctx context.Context, u string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	// #nosec G204 -- opens the local port-forward URL faberctl just built
	return exec.CommandContext(ctx, name, u).Start()
}

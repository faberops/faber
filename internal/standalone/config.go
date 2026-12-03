package standalone

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sigsyaml "sigs.k8s.io/yaml"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/action"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/ui"
)

const (
	// DefaultNamespace is the logical namespace assigned to standalone resources when omitted.
	DefaultNamespace = "faber"
	// DefaultAPIAddr is the default bind address for the standalone HTTP/SSE API server.
	DefaultAPIAddr = ":8080"
	// DefaultPublicURL is the default externally reachable URL for links and notifications.
	DefaultPublicURL = "http://localhost:8080"
	// DefaultLogLevel is the default structured log verbosity.
	DefaultLogLevel = "info"
	// DefaultSQLitePath is the default SQLite database file path in standalone mode.
	DefaultSQLitePath = "/data/faber.db"
	// DefaultCatalogRefreshInterval is the default catalog refresh interval.
	DefaultCatalogRefreshInterval = 15 * time.Minute
	// DefaultRetentionDays is the default run history retention window in days.
	DefaultRetentionDays = 90
)

// Config is the top-level YAML schema for faber.yaml in standalone Docker deployments.
type Config struct {
	Namespace     string                  `json:"namespace,omitempty"`
	Server        ServerConfig            `json:"server,omitempty"`
	Store         StoreConfig             `json:"store,omitempty"`
	Memory        MemoryConfig            `json:"memory,omitempty"`
	Catalog       CatalogConfig           `json:"catalog,omitempty"`
	Kubernetes    *KubernetesConfig       `json:"kubernetes,omitempty"`
	Secrets       map[string]SecretConfig `json:"secrets,omitempty"`
	Connectors    []ConnectorConfig       `json:"connectors,omitempty"`
	Repositories  []RepositoryConfig      `json:"repositories,omitempty"`
	TrustPolicies []TrustPolicyConfig     `json:"trustPolicies,omitempty"`
	Playbooks     []PlaybookConfig        `json:"playbooks,omitempty"`
	Automations   []AutomationConfig      `json:"automations,omitempty"`
	Include       []string                `json:"include,omitempty"`
}

// ServerConfig configures the standalone HTTP/SSE API, optional dedicated webhook server, and logging.
type ServerConfig struct {
	APIAddr     string     `json:"apiAddr,omitempty"`
	WebhookAddr string     `json:"webhookAddr,omitempty"`
	PublicURL   string     `json:"publicUrl,omitempty"`
	LogLevel    string     `json:"logLevel,omitempty"`
	UIEnabled   *bool      `json:"uiEnabled,omitempty"`
	UIReadOnly  bool       `json:"uiReadOnly,omitempty"`
	AuditLog    string     `json:"auditLogPath,omitempty"`
	Auth        AuthConfig `json:"auth,omitempty"`
}

// AuthConfig configures optional API authentication for standalone mode.
type AuthConfig struct {
	Mode                     string   `json:"mode,omitempty"`
	OIDCIssuerURL            string   `json:"oidcIssuerUrl,omitempty"`
	OIDCAudience             string   `json:"oidcAudience,omitempty"`
	OIDCJWKSURL              string   `json:"oidcJwksUrl,omitempty"`
	OIDCUsernameClaim        string   `json:"oidcUsernameClaim,omitempty"`
	OIDCAllowedGroups        []string `json:"oidcAllowedGroups,omitempty"`
	OIDCMutationGroups       []string `json:"oidcMutationGroups,omitempty"`
	TrustedProxyUserHeader   string   `json:"trustedProxyUserHeader,omitempty"`
	TrustedProxyGroupsHeader string   `json:"trustedProxyGroupsHeader,omitempty"`
}

// StoreConfig configures the persistent run, checkpoint, audit, and operational memory store.
type StoreConfig struct {
	Driver          string `json:"driver,omitempty"`
	SQLitePath      string `json:"sqlitePath,omitempty"`
	PostgresDSNEnv  string `json:"postgresDsnEnv,omitempty"`
	PostgresDSNFile string `json:"postgresDsnFile,omitempty"`
	RetentionDays   *int   `json:"retentionDays,omitempty"`
}

// MemoryConfig configures Operational Memory FTS5 and Active Learning.
type MemoryConfig struct {
	Enabled         *bool `json:"enabled,omitempty"`
	LearningEnabled *bool `json:"learningEnabled,omitempty"`
}

// CatalogConfig configures OCI catalog sources and refresh cadence.
type CatalogConfig struct {
	Sources         []string `json:"sources,omitempty"`
	RefreshInterval string   `json:"refreshInterval,omitempty"`
	TokenEnv        string   `json:"tokenEnv,omitempty"`
}

// KubernetesConfig optionally connects standalone Faber to an external Kubernetes cluster
// via kubeconfig for read-only cluster inspection.
type KubernetesConfig struct {
	Kubeconfig    string `json:"kubeconfig,omitempty"`
	KubeconfigEnv string `json:"kubeconfigEnv,omitempty"`
}

// SecretConfig resolves key-value secret material from literal values, environment
// variables, or mounted secret files (such as /run/secrets/*).
type SecretConfig struct {
	Data     map[string]string `json:"data,omitempty"`
	FromEnv  map[string]string `json:"fromEnv,omitempty"`
	FromFile map[string]string `json:"fromFile,omitempty"`
}

// ConnectorConfig declares a Connector in faber.yaml with optional env/file credential shorthands.
type ConnectorConfig struct {
	Name         string                             `json:"name"`
	Type         faberv1beta1.ConnectorType         `json:"type"`
	Default      bool                               `json:"default,omitempty"`
	URL          string                             `json:"url"`
	SecretRef    *faberv1beta1.SecretKeyRef         `json:"secretRef,omitempty"`
	APIKeyEnv    string                             `json:"apiKeyEnv,omitempty"`
	APIKeyFile   string                             `json:"apiKeyFile,omitempty"`
	TokenEnv     string                             `json:"tokenEnv,omitempty"`
	TokenFile    string                             `json:"tokenFile,omitempty"`
	Capabilities []faberv1beta1.ConnectorCapability `json:"capabilities,omitempty"`
	Config       map[string]string                  `json:"config,omitempty"`
	AllowedTools []string                           `json:"allowedTools,omitempty"`
}

// RepositoryConfig declares a Git forge Repository in faber.yaml.
type RepositoryConfig struct {
	Name               string                            `json:"name"`
	Kind               faberv1beta1.RepositoryKind       `json:"kind,omitempty"`
	URL                string                            `json:"url,omitempty"`
	Provider           faberv1beta1.ForgeProvider        `json:"provider"`
	Owner              string                            `json:"owner"`
	Repo               string                            `json:"repo"`
	DefaultBranch      string                            `json:"defaultBranch,omitempty"`
	BranchPrefix       string                            `json:"branchPrefix,omitempty"`
	BaseURL            string                            `json:"baseUrl,omitempty"`
	SecretRef          *faberv1beta1.SecretKeyRef        `json:"secretRef,omitempty"`
	TokenEnv           string                            `json:"tokenEnv,omitempty"`
	TokenFile          string                            `json:"tokenFile,omitempty"`
	Guardrails         faberv1beta1.RepositoryGuardrails `json:"guardrails,omitempty"`
	Context            *faberv1beta1.RepoContextConfig   `json:"context,omitempty"`
	Learning           *faberv1beta1.RepositoryLearning  `json:"learning,omitempty"`
	OwnershipOverrides []faberv1beta1.OwnershipOverride  `json:"ownershipOverrides,omitempty"`
}

// TrustPolicyConfig declares governance ceilings, budgets, change windows, and approver rules.
type TrustPolicyConfig struct {
	Name               string                                   `json:"name"`
	Selector           *faberv1beta1.TrustPolicySelector        `json:"selector,omitempty"`
	DefaultTrust       faberv1beta1.TrustLevel                  `json:"defaultTrust,omitempty"`
	DefaultCeiling     faberv1beta1.TrustLevel                  `json:"defaultCeiling,omitempty"`
	MaxTrust           faberv1beta1.TrustLevel                  `json:"maxTrust,omitempty"`
	ActionCeilings     []faberv1beta1.ActionCeilingRule         `json:"actionCeilings,omitempty"`
	ProtectedWorkloads []faberv1beta1.ProtectedWorkloadSelector `json:"protectedWorkloads,omitempty"`
	Promotion          *faberv1beta1.PromotionCriteria          `json:"promotion,omitempty"`
	Demotion           *faberv1beta1.DemotionPolicy             `json:"demotion,omitempty"`
	Budget             *faberv1beta1.ActionBudgetConfig         `json:"budget,omitempty"`
	Budgets            *faberv1beta1.ActionBudgetConfig         `json:"budgets,omitempty"`
	ChangeWindows      []faberv1beta1.ChangeFreezeWindow        `json:"changeWindows,omitempty"`
	ChangeFreeze       []faberv1beta1.ChangeFreezeWindow        `json:"changeFreeze,omitempty"`
	Approvers          *faberv1beta1.TrustPolicyApprovers       `json:"approvers,omitempty"`
	KillSwitch         bool                                     `json:"killSwitch,omitempty"`
}

// PlaybookConfig declares an inline Playbook in faber.yaml.
type PlaybookConfig struct {
	Name string                    `json:"name"`
	Spec faberv1beta1.PlaybookSpec `json:"spec"`
}

// AutomationConfig binds a Playbook to connectors, repositories, trust level, and parameters.
type AutomationConfig struct {
	Name         string                            `json:"name"`
	Suspended    bool                              `json:"suspended,omitempty"`
	Playbook     string                            `json:"playbook,omitempty"`
	PlaybookRef  *faberv1beta1.LocalObjectRef      `json:"playbookRef,omitempty"`
	PlaybookOCI  string                            `json:"playbookOci,omitempty"`
	Connectors   []string                          `json:"connectors,omitempty"`
	Notify       []string                          `json:"notify,omitempty"`
	Repositories []string                          `json:"repositories,omitempty"`
	Trust        faberv1beta1.TrustLevel           `json:"trust,omitempty"`
	Parameters   map[string]string                 `json:"parameters,omitempty"`
	Memory       *bool                             `json:"memory,omitempty"`
	Triggers     []faberv1beta1.PlaybookTrigger    `json:"triggers,omitempty"`
	Overrides    *faberv1beta1.AutomationOverrides `json:"overrides,omitempty"`
}

// LoadOptions customizes environment lookup and path resolution when loading config.
type LoadOptions struct {
	LookupEnv func(string) (string, bool)
	ReadFile  func(string) ([]byte, error)
}

// LoadedBundle holds the validated standalone configuration and all synthesized
// Kubernetes-compatible runtime objects ready to seed into the in-memory client.
type LoadedBundle struct {
	ConfigPath             string
	Config                 Config
	CatalogRefreshInterval time.Duration
	CatalogToken           string
	PostgresDSN            string
	KubeconfigPath         string
	UIEnabled              bool
	MemoryEnabled          bool
	LearningEnabled        bool
	RetentionDays          int
	IncludedFiles          []string

	Secrets       []*corev1.Secret
	ConfigMaps    []*corev1.ConfigMap
	Connectors    []*faberv1beta1.Connector
	Repositories  []*faberv1beta1.Repository
	Playbooks     []*faberv1beta1.Playbook
	TrustPolicies []*faberv1beta1.TrustPolicy
	Automations   []*faberv1beta1.Automation
}

// Summary returns a concise multi-line human-readable summary suitable for --validate.
func (b *LoadedBundle) Summary() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Config valid: %s\n", b.ConfigPath)
	fmt.Fprintf(&sb, "  namespace:      %s\n", b.Config.Namespace)
	fmt.Fprintf(&sb, "  apiAddr:        %s\n", b.Config.Server.APIAddr)
	if b.Config.Server.WebhookAddr != "" {
		fmt.Fprintf(&sb, "  webhookAddr:    %s\n", b.Config.Server.WebhookAddr)
	}
	fmt.Fprintf(&sb, "  store:          %s", b.Config.Store.Driver)
	if b.Config.Store.Driver == store.DriverSQLite {
		fmt.Fprintf(&sb, " (%s)", b.Config.Store.SQLitePath)
	}
	sb.WriteByte('\n')
	fmt.Fprintf(&sb, "  memory:         enabled=%t learning=%t\n", b.MemoryEnabled, b.LearningEnabled)
	fmt.Fprintf(&sb, "  kubernetes:     external=%t\n", b.KubeconfigPath != "")
	fmt.Fprintf(&sb, "  resources:      %d secret(s), %d connector(s), %d repository(ies), %d playbook(s), %d trustPolicy(ies), %d automation(s)\n",
		len(b.Secrets), len(b.Connectors), len(b.Repositories), len(b.Playbooks), len(b.TrustPolicies), len(b.Automations))
	if len(b.IncludedFiles) > 0 {
		fmt.Fprintf(&sb, "  included files: %d\n", len(b.IncludedFiles))
	}
	return sb.String()
}

// LoadConfig reads, merges includes (including raw Kubernetes CRD YAML from faber.d/),
// resolves secrets, synthesizes Faber objects, and validates the complete bundle.
func LoadConfig(path string, opts ...LoadOptions) (*LoadedBundle, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("standalone: config file path is required")
	}
	var opt LoadOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	lookupEnv := opt.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	readFile := opt.ReadFile
	if readFile == nil {
		readFile = os.ReadFile
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("standalone: resolve config path %q: %w", path, err)
	}
	raw, err := readFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("standalone: read config %q: %w", absPath, err)
	}

	var cfg Config
	if err := sigsyaml.UnmarshalStrict(raw, &cfg); err != nil {
		return nil, fmt.Errorf("standalone: parse %q: %w", absPath, err)
	}

	baseDir := filepath.Dir(absPath)
	applyDefaults(&cfg)

	bundle := &LoadedBundle{
		ConfigPath: absPath,
		Config:     cfg,
	}

	// Collect raw K8s objects and standalone fragments from include globs/directories.
	includePatterns := cfg.Include
	implicitInclude := false
	if len(includePatterns) == 0 {
		defaultDir := filepath.Join(baseDir, "faber.d")
		if info, statErr := os.Stat(defaultDir); statErr == nil && info.IsDir() {
			includePatterns = []string{
				filepath.Join("faber.d", "*.yaml"),
				filepath.Join("faber.d", "*.yml"),
			}
			implicitInclude = true
		}
	}

	includedPaths, err := expandIncludePaths(baseDir, includePatterns, implicitInclude)
	if err != nil {
		return nil, err
	}
	bundle.IncludedFiles = includedPaths

	var rawSecrets []*corev1.Secret
	var rawConfigMaps []*corev1.ConfigMap
	var rawConnectors []*faberv1beta1.Connector
	var rawRepositories []*faberv1beta1.Repository
	var rawPlaybooks []*faberv1beta1.Playbook
	var rawTrustPolicies []*faberv1beta1.TrustPolicy
	var rawAutomations []*faberv1beta1.Automation

	for _, incPath := range includedPaths {
		incRaw, readErr := readFile(incPath)
		if readErr != nil {
			return nil, fmt.Errorf("standalone: read included file %q: %w", incPath, readErr)
		}
		docs, splitErr := splitYAMLDocuments(incRaw)
		if splitErr != nil {
			return nil, fmt.Errorf("standalone: parse YAML in %q: %w", incPath, splitErr)
		}
		for docIdx, docBytes := range docs {
			var probe struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
			}
			if uErr := sigsyaml.Unmarshal(docBytes, &probe); uErr != nil {
				return nil, fmt.Errorf("standalone: parse document %d in %q: %w", docIdx+1, incPath, uErr)
			}
			kind := strings.TrimSpace(probe.Kind)
			if kind == "" {
				var frag Config
				if uErr := sigsyaml.UnmarshalStrict(docBytes, &frag); uErr != nil {
					return nil, fmt.Errorf("standalone: parse config fragment %d in %q: %w", docIdx+1, incPath, uErr)
				}
				mergeConfigFragment(&cfg, &frag)
				continue
			}
			if err := decodeK8sDocument(kind, docBytes, cfg.Namespace,
				&rawSecrets, &rawConfigMaps, &rawConnectors, &rawRepositories,
				&rawPlaybooks, &rawTrustPolicies, &rawAutomations); err != nil {
				return nil, fmt.Errorf("standalone: %s (doc %d): %w", incPath, docIdx+1, err)
			}
		}
	}
	bundle.Config = cfg

	// Normalize scalar settings & validate server/store/catalog/k8s config.
	if err := resolveRuntimeSettings(bundle, baseDir, lookupEnv, readFile); err != nil {
		return nil, err
	}

	// Build Secrets map (explicit secrets + raw K8s Secrets + connector/repo shorthand Secrets).
	secretMap := make(map[string]*corev1.Secret)
	addSecret := func(sec *corev1.Secret) error {
		key := sec.Namespace + "/" + sec.Name
		if _, dup := secretMap[key]; dup {
			return fmt.Errorf("standalone: duplicate secret %q", key)
		}
		secretMap[key] = sec
		return nil
	}

	for _, sec := range rawSecrets {
		if err := addSecret(sec); err != nil {
			return nil, err
		}
	}
	secretNames := make([]string, 0, len(cfg.Secrets))
	for name := range cfg.Secrets {
		secretNames = append(secretNames, name)
	}
	sort.Strings(secretNames)
	for _, name := range secretNames {
		sec, err := synthesizeSecret(cfg.Namespace, name, cfg.Secrets[name], baseDir, lookupEnv, readFile)
		if err != nil {
			return nil, err
		}
		if err := addSecret(sec); err != nil {
			return nil, err
		}
	}

	// Synthesize Connectors (and shorthand Secrets).
	connectors := make([]*faberv1beta1.Connector, 0, len(cfg.Connectors)+len(rawConnectors))
	for i := range cfg.Connectors {
		conn, synthSec, err := synthesizeConnector(cfg.Namespace, cfg.Connectors[i], baseDir, lookupEnv, readFile)
		if err != nil {
			return nil, fmt.Errorf("standalone: connectors[%d] (%s): %w", i, cfg.Connectors[i].Name, err)
		}
		if synthSec != nil {
			if err := addSecret(synthSec); err != nil {
				return nil, err
			}
		}
		connectors = append(connectors, conn)
	}
	for _, c := range rawConnectors {
		normalizeLLMConnectorConfig(c)
		connectors = append(connectors, c)
	}

	// Synthesize Repositories (and shorthand Secrets).
	repositories := make([]*faberv1beta1.Repository, 0, len(cfg.Repositories)+len(rawRepositories))
	for i := range cfg.Repositories {
		repo, synthSec, err := synthesizeRepository(cfg.Namespace, cfg.Repositories[i], baseDir, lookupEnv, readFile)
		if err != nil {
			return nil, fmt.Errorf("standalone: repositories[%d] (%s): %w", i, cfg.Repositories[i].Name, err)
		}
		if synthSec != nil {
			if err := addSecret(synthSec); err != nil {
				return nil, err
			}
		}
		repositories = append(repositories, repo)
	}
	repositories = append(repositories, rawRepositories...)

	// Synthesize TrustPolicies.
	trustPolicies := make([]*faberv1beta1.TrustPolicy, 0, len(cfg.TrustPolicies)+len(rawTrustPolicies))
	for i := range cfg.TrustPolicies {
		tp, err := synthesizeTrustPolicy(cfg.Namespace, cfg.TrustPolicies[i])
		if err != nil {
			return nil, fmt.Errorf("standalone: trustPolicies[%d] (%s): %w", i, cfg.TrustPolicies[i].Name, err)
		}
		trustPolicies = append(trustPolicies, tp)
	}
	trustPolicies = append(trustPolicies, rawTrustPolicies...)

	// Synthesize Playbooks.
	playbooks := make([]*faberv1beta1.Playbook, 0, len(cfg.Playbooks)+len(rawPlaybooks))
	for i := range cfg.Playbooks {
		pb, err := synthesizePlaybook(cfg.Namespace, cfg.Playbooks[i])
		if err != nil {
			return nil, fmt.Errorf("standalone: playbooks[%d] (%s): %w", i, cfg.Playbooks[i].Name, err)
		}
		playbooks = append(playbooks, pb)
	}
	playbooks = append(playbooks, rawPlaybooks...)

	pbByKey := make(map[string]*faberv1beta1.Playbook, len(playbooks))
	for _, pb := range playbooks {
		key := pb.Namespace + "/" + pb.Name
		if _, dup := pbByKey[key]; dup {
			return nil, fmt.Errorf("standalone: duplicate playbook %q", key)
		}
		pbByKey[key] = pb
	}

	// Synthesize Automations (handling optional per-automation triggers by cloning the referenced Playbook).
	automations := make([]*faberv1beta1.Automation, 0, len(cfg.Automations)+len(rawAutomations))
	for i := range cfg.Automations {
		auto, extraPB, err := synthesizeAutomation(cfg.Namespace, cfg.Automations[i], pbByKey)
		if err != nil {
			return nil, fmt.Errorf("standalone: automations[%d] (%s): %w", i, cfg.Automations[i].Name, err)
		}
		if extraPB != nil {
			key := extraPB.Namespace + "/" + extraPB.Name
			if _, dup := pbByKey[key]; dup {
				return nil, fmt.Errorf("standalone: synthesized playbook name collision %q", key)
			}
			pbByKey[key] = extraPB
			playbooks = append(playbooks, extraPB)
		}
		automations = append(automations, auto)
	}
	automations = append(automations, rawAutomations...)

	// Sort secrets deterministically.
	secrets := make([]*corev1.Secret, 0, len(secretMap))
	for _, sec := range secretMap {
		secrets = append(secrets, sec)
	}
	sort.Slice(secrets, func(i, j int) bool {
		if secrets[i].Namespace != secrets[j].Namespace {
			return secrets[i].Namespace < secrets[j].Namespace
		}
		return secrets[i].Name < secrets[j].Name
	})

	bundle.Secrets = secrets
	bundle.ConfigMaps = rawConfigMaps
	bundle.Connectors = connectors
	bundle.Repositories = repositories
	bundle.Playbooks = playbooks
	bundle.TrustPolicies = trustPolicies
	bundle.Automations = automations

	if err := validateBundle(bundle, secretMap); err != nil {
		return nil, err
	}

	return bundle, nil
}

func applyDefaults(cfg *Config) {
	cfg.Namespace = strings.TrimSpace(cfg.Namespace)
	if cfg.Namespace == "" {
		cfg.Namespace = DefaultNamespace
	}
	cfg.Server.APIAddr = strings.TrimSpace(cfg.Server.APIAddr)
	if cfg.Server.APIAddr == "" {
		cfg.Server.APIAddr = DefaultAPIAddr
	}
	cfg.Server.WebhookAddr = strings.TrimSpace(cfg.Server.WebhookAddr)
	cfg.Server.PublicURL = strings.TrimRight(strings.TrimSpace(cfg.Server.PublicURL), "/")
	if cfg.Server.PublicURL == "" {
		cfg.Server.PublicURL = DefaultPublicURL
	}
	cfg.Server.LogLevel = strings.TrimSpace(cfg.Server.LogLevel)
	if cfg.Server.LogLevel == "" {
		cfg.Server.LogLevel = DefaultLogLevel
	}
	cfg.Store.Driver = strings.ToLower(strings.TrimSpace(cfg.Store.Driver))
	if cfg.Store.Driver == "" {
		cfg.Store.Driver = store.DriverSQLite
	}
	cfg.Store.SQLitePath = strings.TrimSpace(cfg.Store.SQLitePath)
	if cfg.Store.Driver == store.DriverSQLite && cfg.Store.SQLitePath == "" {
		cfg.Store.SQLitePath = DefaultSQLitePath
	}
	cfg.Catalog.RefreshInterval = strings.TrimSpace(cfg.Catalog.RefreshInterval)
	if cfg.Catalog.RefreshInterval == "" {
		cfg.Catalog.RefreshInterval = DefaultCatalogRefreshInterval.String()
	}
}

func resolveRuntimeSettings(
	bundle *LoadedBundle,
	baseDir string,
	lookupEnv func(string) (string, bool),
	readFile func(string) ([]byte, error),
) error {
	cfg := &bundle.Config

	if _, err := observability.ParseLogLevel(cfg.Server.LogLevel); err != nil {
		return fmt.Errorf("standalone: server.logLevel: %w", err)
	}
	parsedURL, err := url.Parse(cfg.Server.PublicURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return fmt.Errorf("standalone: server.publicUrl %q must be a valid http or https URL", cfg.Server.PublicURL)
	}
	authMode := ui.AuthMode(strings.ToLower(strings.TrimSpace(cfg.Server.Auth.Mode)))
	if authMode == "" {
		authMode = ui.AuthModeNone
	}
	switch authMode {
	case ui.AuthModeNone, ui.AuthModeOIDC, ui.AuthModeTrustedProxy:
	case ui.AuthModeK8s:
		return errors.New("standalone: server.auth.mode=k8s is not supported in standalone mode; use none, oidc, or trusted-proxy")
	default:
		return fmt.Errorf("standalone: unsupported server.auth.mode %q", cfg.Server.Auth.Mode)
	}
	cfg.Server.Auth.Mode = string(authMode)

	bundle.UIEnabled = true
	if cfg.Server.UIEnabled != nil {
		bundle.UIEnabled = *cfg.Server.UIEnabled
	}
	bundle.MemoryEnabled = true
	if cfg.Memory.Enabled != nil {
		bundle.MemoryEnabled = *cfg.Memory.Enabled
	}
	bundle.LearningEnabled = true
	if cfg.Memory.LearningEnabled != nil {
		bundle.LearningEnabled = *cfg.Memory.LearningEnabled
	}
	bundle.RetentionDays = DefaultRetentionDays
	if cfg.Store.RetentionDays != nil {
		if *cfg.Store.RetentionDays < 0 {
			return fmt.Errorf("standalone: store.retentionDays must be non-negative, got %d", *cfg.Store.RetentionDays)
		}
		bundle.RetentionDays = *cfg.Store.RetentionDays
	}

	switch cfg.Store.Driver {
	case store.DriverSQLite:
		if strings.TrimSpace(cfg.Store.SQLitePath) == "" {
			return errors.New("standalone: store.sqlitePath is required when store.driver=sqlite")
		}
	case store.DriverPostgres:
		dsn, dsnErr := resolveSecretValue(
			"store.postgresDsn",
			cfg.Store.PostgresDSNEnv,
			cfg.Store.PostgresDSNFile,
			baseDir,
			lookupEnv,
			readFile,
		)
		if dsnErr != nil {
			return fmt.Errorf("standalone: store.driver=postgres requires store.postgresDsnEnv or store.postgresDsnFile: %w", dsnErr)
		}
		bundle.PostgresDSN = dsn
	default:
		return fmt.Errorf("standalone: unsupported store.driver %q (expected %q or %q)", cfg.Store.Driver, store.DriverSQLite, store.DriverPostgres)
	}

	refreshDur, err := time.ParseDuration(cfg.Catalog.RefreshInterval)
	if err != nil || refreshDur <= 0 {
		return fmt.Errorf("standalone: catalog.refreshInterval %q must be a positive duration", cfg.Catalog.RefreshInterval)
	}
	bundle.CatalogRefreshInterval = refreshDur

	if envName := strings.TrimSpace(cfg.Catalog.TokenEnv); envName != "" {
		if v, ok := lookupEnv(envName); ok && strings.TrimSpace(v) != "" {
			bundle.CatalogToken = strings.TrimSpace(v)
		}
	}

	if cfg.Kubernetes != nil {
		kcPath := strings.TrimSpace(cfg.Kubernetes.Kubeconfig)
		kcEnv := strings.TrimSpace(cfg.Kubernetes.KubeconfigEnv)
		if kcPath != "" && kcEnv != "" {
			return errors.New("standalone: kubernetes.kubeconfig and kubernetes.kubeconfigEnv are mutually exclusive")
		}
		if kcEnv != "" {
			v, ok := lookupEnv(kcEnv)
			if !ok || strings.TrimSpace(v) == "" {
				return fmt.Errorf("standalone: kubernetes.kubeconfigEnv %q is not set or empty", kcEnv)
			}
			kcPath = strings.TrimSpace(v)
		}
		if kcPath != "" {
			if !filepath.IsAbs(kcPath) {
				kcPath = filepath.Join(baseDir, kcPath)
			}
			bundle.KubeconfigPath = kcPath
		}
	}

	return nil
}

func expandIncludePaths(baseDir string, patterns []string, implicit bool) ([]string, error) {
	seen := make(map[string]struct{})
	var out []string

	for _, rawPattern := range patterns {
		pat := strings.TrimSpace(rawPattern)
		if pat == "" {
			continue
		}
		resolved := pat
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(baseDir, resolved)
		}

		// If pattern points directly to an existing directory, load *.yaml and *.yml inside it.
		if info, err := os.Stat(resolved); err == nil && info.IsDir() {
			for _, ext := range []string{"*.yaml", "*.yml"} {
				matches, gErr := filepath.Glob(filepath.Join(resolved, ext))
				if gErr != nil {
					return nil, fmt.Errorf("standalone: expand include dir %q: %w", pat, gErr)
				}
				for _, m := range matches {
					absM, absErr := filepath.Abs(m)
					if absErr != nil {
						return nil, fmt.Errorf("standalone: resolve include path %q: %w", m, absErr)
					}
					if _, dup := seen[absM]; !dup {
						seen[absM] = struct{}{}
						out = append(out, absM)
					}
				}
			}
			continue
		}

		hasGlob := strings.ContainsAny(pat, "*?[")
		if !hasGlob {
			if _, err := os.Stat(resolved); err != nil {
				if implicit {
					continue
				}
				return nil, fmt.Errorf("standalone: include file %q: %w", pat, err)
			}
			absM, absErr := filepath.Abs(resolved)
			if absErr != nil {
				return nil, fmt.Errorf("standalone: resolve include path %q: %w", resolved, absErr)
			}
			if _, dup := seen[absM]; !dup {
				seen[absM] = struct{}{}
				out = append(out, absM)
			}
			continue
		}

		matches, err := filepath.Glob(resolved)
		if err != nil {
			return nil, fmt.Errorf("standalone: invalid include pattern %q: %w", pat, err)
		}
		for _, m := range matches {
			info, sErr := os.Stat(m)
			if sErr != nil || info.IsDir() {
				continue
			}
			absM, absErr := filepath.Abs(m)
			if absErr != nil {
				return nil, fmt.Errorf("standalone: resolve include path %q: %w", m, absErr)
			}
			if _, dup := seen[absM]; !dup {
				seen[absM] = struct{}{}
				out = append(out, absM)
			}
		}
	}

	sort.Strings(out)
	return out, nil
}

func splitYAMLDocuments(raw []byte) ([][]byte, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var docs [][]byte
	for {
		var node yaml.Node
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if node.Kind == 0 || (node.Kind == yaml.DocumentNode && len(node.Content) == 0) {
			continue
		}
		// Skip empty/null YAML documents (for example comment-only documents between ---).
		if node.Kind == yaml.DocumentNode && len(node.Content) == 1 && node.Content[0].Tag == "!!null" {
			continue
		}
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(&node); err != nil {
			return nil, errors.Join(err, enc.Close())
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(buf.Bytes())) == 0 {
			continue
		}
		docs = append(docs, buf.Bytes())
	}
	return docs, nil
}

func mergeConfigFragment(dst, frag *Config) {
	if len(frag.Secrets) > 0 {
		if dst.Secrets == nil {
			dst.Secrets = make(map[string]SecretConfig, len(frag.Secrets))
		}
		for k, v := range frag.Secrets {
			dst.Secrets[k] = v
		}
	}
	dst.Connectors = append(dst.Connectors, frag.Connectors...)
	dst.Repositories = append(dst.Repositories, frag.Repositories...)
	dst.TrustPolicies = append(dst.TrustPolicies, frag.TrustPolicies...)
	dst.Playbooks = append(dst.Playbooks, frag.Playbooks...)
	dst.Automations = append(dst.Automations, frag.Automations...)
}

func decodeK8sDocument(
	kind string,
	docBytes []byte,
	defaultNS string,
	secrets *[]*corev1.Secret,
	configMaps *[]*corev1.ConfigMap,
	connectors *[]*faberv1beta1.Connector,
	repositories *[]*faberv1beta1.Repository,
	playbooks *[]*faberv1beta1.Playbook,
	trustPolicies *[]*faberv1beta1.TrustPolicy,
	automations *[]*faberv1beta1.Automation,
) error {
	switch kind {
	case "Secret":
		var obj corev1.Secret
		if err := sigsyaml.Unmarshal(docBytes, &obj); err != nil {
			return fmt.Errorf("decode Secret: %w", err)
		}
		if strings.TrimSpace(obj.Name) == "" {
			return errors.New("secret metadata.name is required")
		}
		if strings.TrimSpace(obj.Namespace) == "" {
			obj.Namespace = defaultNS
		}
		if len(obj.StringData) > 0 {
			if obj.Data == nil {
				obj.Data = make(map[string][]byte, len(obj.StringData))
			}
			for k, v := range obj.StringData {
				obj.Data[k] = []byte(v)
			}
			obj.StringData = nil
		}
		*secrets = append(*secrets, &obj)
	case "ConfigMap":
		var obj corev1.ConfigMap
		if err := sigsyaml.Unmarshal(docBytes, &obj); err != nil {
			return fmt.Errorf("decode ConfigMap: %w", err)
		}
		if strings.TrimSpace(obj.Name) == "" {
			return errors.New("configmap metadata.name is required")
		}
		if strings.TrimSpace(obj.Namespace) == "" {
			obj.Namespace = defaultNS
		}
		*configMaps = append(*configMaps, &obj)
	case "Connector":
		var obj faberv1beta1.Connector
		if err := sigsyaml.Unmarshal(docBytes, &obj); err != nil {
			return fmt.Errorf("decode Connector: %w", err)
		}
		if strings.TrimSpace(obj.Name) == "" {
			return errors.New("connector metadata.name is required")
		}
		if strings.TrimSpace(obj.Namespace) == "" {
			obj.Namespace = defaultNS
		}
		*connectors = append(*connectors, &obj)
	case "Repository":
		var obj faberv1beta1.Repository
		if err := sigsyaml.Unmarshal(docBytes, &obj); err != nil {
			return fmt.Errorf("decode Repository: %w", err)
		}
		if strings.TrimSpace(obj.Name) == "" {
			return errors.New("repository metadata.name is required")
		}
		if strings.TrimSpace(obj.Namespace) == "" {
			obj.Namespace = defaultNS
		}
		*repositories = append(*repositories, &obj)
	case "Playbook":
		var obj faberv1beta1.Playbook
		if err := sigsyaml.Unmarshal(docBytes, &obj); err != nil {
			return fmt.Errorf("decode Playbook: %w", err)
		}
		if strings.TrimSpace(obj.Name) == "" {
			return errors.New("playbook metadata.name is required")
		}
		if strings.TrimSpace(obj.Namespace) == "" {
			obj.Namespace = defaultNS
		}
		*playbooks = append(*playbooks, &obj)
	case "TrustPolicy":
		var obj faberv1beta1.TrustPolicy
		if err := sigsyaml.Unmarshal(docBytes, &obj); err != nil {
			return fmt.Errorf("decode TrustPolicy: %w", err)
		}
		if strings.TrimSpace(obj.Name) == "" {
			return errors.New("trustpolicy metadata.name is required")
		}
		if strings.TrimSpace(obj.Namespace) == "" {
			obj.Namespace = defaultNS
		}
		*trustPolicies = append(*trustPolicies, &obj)
	case "Automation":
		var obj faberv1beta1.Automation
		if err := sigsyaml.Unmarshal(docBytes, &obj); err != nil {
			return fmt.Errorf("decode Automation: %w", err)
		}
		if strings.TrimSpace(obj.Name) == "" {
			return errors.New("automation metadata.name is required")
		}
		if strings.TrimSpace(obj.Namespace) == "" {
			obj.Namespace = defaultNS
		}
		*automations = append(*automations, &obj)
	default:
		return fmt.Errorf("unsupported Kubernetes resource kind %q in standalone drop-in", kind)
	}
	return nil
}

func synthesizeSecret(
	namespace, name string,
	cfg SecretConfig,
	baseDir string,
	lookupEnv func(string) (string, bool),
	readFile func(string) ([]byte, error),
) (*corev1.Secret, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("standalone: secret name must not be empty")
	}
	data := make(map[string][]byte)
	setKey := func(k, v string) error {
		k = strings.TrimSpace(k)
		if k == "" {
			return fmt.Errorf("standalone: secret %q has an empty key", name)
		}
		if _, dup := data[k]; dup {
			return fmt.Errorf("standalone: secret %q defines key %q more than once", name, k)
		}
		data[k] = []byte(v)
		return nil
	}

	for k, v := range cfg.Data {
		if err := setKey(k, v); err != nil {
			return nil, err
		}
	}
	for k, envName := range cfg.FromEnv {
		envName = strings.TrimSpace(envName)
		if envName == "" {
			return nil, fmt.Errorf("standalone: secret %q key %q: fromEnv variable name is empty", name, k)
		}
		v, ok := lookupEnv(envName)
		if !ok || strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("standalone: secret %q key %q: environment variable %q is not set or empty", name, k, envName)
		}
		if err := setKey(k, v); err != nil {
			return nil, err
		}
	}
	for k, filePath := range cfg.FromFile {
		val, err := readSecretFile(filePath, baseDir, readFile)
		if err != nil {
			return nil, fmt.Errorf("standalone: secret %q key %q: %w", name, k, err)
		}
		if err := setKey(k, val); err != nil {
			return nil, err
		}
	}

	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Data: data,
	}, nil
}

func resolveSecretValue(
	label, envName, filePath, baseDir string,
	lookupEnv func(string) (string, bool),
	readFile func(string) ([]byte, error),
) (string, error) {
	envName = strings.TrimSpace(envName)
	filePath = strings.TrimSpace(filePath)
	if envName != "" && filePath != "" {
		return "", fmt.Errorf("%s: env and file sources are mutually exclusive", label)
	}
	if envName == "" && filePath == "" {
		return "", fmt.Errorf("%s: no env or file source configured", label)
	}
	if envName != "" {
		v, ok := lookupEnv(envName)
		if !ok || strings.TrimSpace(v) == "" {
			return "", fmt.Errorf("%s: environment variable %q is not set or empty", label, envName)
		}
		return strings.TrimSpace(v), nil
	}
	return readSecretFile(filePath, baseDir, readFile)
}

func readSecretFile(filePath, baseDir string, readFile func(string) ([]byte, error)) (string, error) {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return "", errors.New("secret file path is empty")
	}
	resolved := filePath
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(baseDir, resolved)
	}
	raw, err := readFile(resolved)
	if err != nil {
		return "", fmt.Errorf("read secret file %q: %w", resolved, err)
	}
	trimmed := strings.TrimRight(string(raw), "\r\n")
	if strings.TrimSpace(trimmed) == "" {
		return "", fmt.Errorf("secret file %q is empty", resolved)
	}
	return trimmed, nil
}

func synthesizeConnector(
	namespace string,
	cfg ConnectorConfig,
	baseDir string,
	lookupEnv func(string) (string, bool),
	readFile func(string) ([]byte, error),
) (*faberv1beta1.Connector, *corev1.Secret, error) {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		return nil, nil, errors.New("name is required")
	}
	hasAPIKey := strings.TrimSpace(cfg.APIKeyEnv) != "" || strings.TrimSpace(cfg.APIKeyFile) != ""
	hasToken := strings.TrimSpace(cfg.TokenEnv) != "" || strings.TrimSpace(cfg.TokenFile) != ""

	sources := 0
	if cfg.SecretRef != nil {
		sources++
	}
	if hasAPIKey {
		sources++
	}
	if hasToken {
		sources++
	}
	if sources > 1 {
		return nil, nil, errors.New("secretRef, apiKeyEnv/apiKeyFile, and tokenEnv/tokenFile are mutually exclusive")
	}

	var synthSecret *corev1.Secret
	secretRef := cfg.SecretRef
	if hasAPIKey {
		val, err := resolveSecretValue("apiKey", cfg.APIKeyEnv, cfg.APIKeyFile, baseDir, lookupEnv, readFile)
		if err != nil {
			return nil, nil, err
		}
		secName := "faber-conn-" + name
		synthSecret = &corev1.Secret{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metav1.ObjectMeta{Name: secName, Namespace: namespace},
			Data:       map[string][]byte{"apiKey": []byte(val)},
		}
		secretRef = &faberv1beta1.SecretKeyRef{Name: secName, Key: "apiKey"}
	} else if hasToken {
		val, err := resolveSecretValue("token", cfg.TokenEnv, cfg.TokenFile, baseDir, lookupEnv, readFile)
		if err != nil {
			return nil, nil, err
		}
		secName := "faber-conn-" + name
		synthSecret = &corev1.Secret{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metav1.ObjectMeta{Name: secName, Namespace: namespace},
			Data:       map[string][]byte{"token": []byte(val)},
		}
		secretRef = &faberv1beta1.SecretKeyRef{Name: secName, Key: "token"}
	}

	var cfgMap map[string]string
	if len(cfg.Config) > 0 {
		cfgMap = make(map[string]string, len(cfg.Config))
		for k, v := range cfg.Config {
			cfgMap[k] = v
		}
	}

	conn := &faberv1beta1.Connector{
		TypeMeta: metav1.TypeMeta{
			APIVersion: faberv1beta1.GroupVersion.String(),
			Kind:       "Connector",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: faberv1beta1.ConnectorSpec{
			Type:         cfg.Type,
			URL:          strings.TrimSpace(cfg.URL),
			SecretRef:    secretRef,
			Capabilities: append([]faberv1beta1.ConnectorCapability(nil), cfg.Capabilities...),
			Default:      cfg.Default,
			Config:       cfgMap,
			AllowedTools: append([]string(nil), cfg.AllowedTools...),
		},
	}
	normalizeLLMConnectorConfig(conn)
	return conn, synthSecret, nil
}

func normalizeLLMConnectorConfig(conn *faberv1beta1.Connector) {
	if conn == nil || conn.Spec.Type != faberv1beta1.ConnectorTypeLLM || conn.Spec.Config == nil {
		return
	}
	model := strings.TrimSpace(conn.Spec.Config["model"])
	defModel := strings.TrimSpace(conn.Spec.Config["defaultModel"])
	if model != "" && defModel == "" {
		conn.Spec.Config["defaultModel"] = model
	} else if defModel != "" && model == "" {
		conn.Spec.Config["model"] = defModel
	}
}

func synthesizeRepository(
	namespace string,
	cfg RepositoryConfig,
	baseDir string,
	lookupEnv func(string) (string, bool),
	readFile func(string) ([]byte, error),
) (*faberv1beta1.Repository, *corev1.Secret, error) {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		return nil, nil, errors.New("name is required")
	}
	hasToken := strings.TrimSpace(cfg.TokenEnv) != "" || strings.TrimSpace(cfg.TokenFile) != ""
	if cfg.SecretRef != nil && hasToken {
		return nil, nil, errors.New("secretRef and tokenEnv/tokenFile are mutually exclusive")
	}

	var synthSecret *corev1.Secret
	tokenRef := cfg.SecretRef
	if hasToken {
		val, err := resolveSecretValue("token", cfg.TokenEnv, cfg.TokenFile, baseDir, lookupEnv, readFile)
		if err != nil {
			return nil, nil, err
		}
		secName := "faber-repo-" + name
		synthSecret = &corev1.Secret{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metav1.ObjectMeta{Name: secName, Namespace: namespace},
			Data:       map[string][]byte{"token": []byte(val)},
		}
		tokenRef = &faberv1beta1.SecretKeyRef{Name: secName, Key: "token"}
	}

	kind := cfg.Kind
	if kind == "" {
		kind = faberv1beta1.RepositoryKindGitOps
	}
	repo := &faberv1beta1.Repository{
		TypeMeta: metav1.TypeMeta{
			APIVersion: faberv1beta1.GroupVersion.String(),
			Kind:       "Repository",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: faberv1beta1.RepositorySpec{
			Kind: kind,
			URL:  strings.TrimSpace(cfg.URL),
			Forge: faberv1beta1.ForgeConfig{
				Provider:       cfg.Provider,
				BaseURL:        strings.TrimSpace(cfg.BaseURL),
				Owner:          strings.TrimSpace(cfg.Owner),
				Repo:           strings.TrimSpace(cfg.Repo),
				DefaultBranch:  strings.TrimSpace(cfg.DefaultBranch),
				BranchPrefix:   strings.TrimSpace(cfg.BranchPrefix),
				TokenSecretRef: tokenRef,
			},
			Context:            cfg.Context,
			Guardrails:         cfg.Guardrails,
			Learning:           cfg.Learning,
			OwnershipOverrides: append([]faberv1beta1.OwnershipOverride(nil), cfg.OwnershipOverrides...),
		},
	}
	return repo, synthSecret, nil
}

func synthesizeTrustPolicy(namespace string, cfg TrustPolicyConfig) (*faberv1beta1.TrustPolicy, error) {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		return nil, errors.New("name is required")
	}
	ceiling := cfg.DefaultCeiling
	if ceiling == "" {
		ceiling = cfg.DefaultTrust
	}
	if ceiling == "" {
		ceiling = cfg.MaxTrust
	}
	if ceiling == "" {
		ceiling = faberv1beta1.TrustLevelHITL
	}
	budgets := cfg.Budgets
	if budgets == nil {
		budgets = cfg.Budget
	}
	freeze := cfg.ChangeFreeze
	if len(freeze) == 0 {
		freeze = cfg.ChangeWindows
	}

	return &faberv1beta1.TrustPolicy{
		TypeMeta: metav1.TypeMeta{
			APIVersion: faberv1beta1.GroupVersion.String(),
			Kind:       "TrustPolicy",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: faberv1beta1.TrustPolicySpec{
			Selector:           cfg.Selector,
			DefaultCeiling:     ceiling,
			ActionCeilings:     append([]faberv1beta1.ActionCeilingRule(nil), cfg.ActionCeilings...),
			ProtectedWorkloads: append([]faberv1beta1.ProtectedWorkloadSelector(nil), cfg.ProtectedWorkloads...),
			Promotion:          cfg.Promotion,
			Demotion:           cfg.Demotion,
			Budgets:            budgets,
			ChangeFreeze:       append([]faberv1beta1.ChangeFreezeWindow(nil), freeze...),
			Approvers:          cfg.Approvers,
			KillSwitch:         cfg.KillSwitch,
		},
	}, nil
}

func synthesizePlaybook(namespace string, cfg PlaybookConfig) (*faberv1beta1.Playbook, error) {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		return nil, errors.New("name is required")
	}
	return &faberv1beta1.Playbook{
		TypeMeta: metav1.TypeMeta{
			APIVersion: faberv1beta1.GroupVersion.String(),
			Kind:       "Playbook",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: cfg.Spec,
	}, nil
}

func synthesizeAutomation(
	namespace string,
	cfg AutomationConfig,
	pbByKey map[string]*faberv1beta1.Playbook,
) (*faberv1beta1.Automation, *faberv1beta1.Playbook, error) {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		return nil, nil, errors.New("name is required")
	}

	pbRefName := strings.TrimSpace(cfg.Playbook)
	if cfg.PlaybookRef != nil && strings.TrimSpace(cfg.PlaybookRef.Name) != "" {
		if pbRefName != "" && pbRefName != strings.TrimSpace(cfg.PlaybookRef.Name) {
			return nil, nil, errors.New("playbook and playbookRef conflict")
		}
		pbRefName = strings.TrimSpace(cfg.PlaybookRef.Name)
	}
	pbOCI := strings.TrimSpace(cfg.PlaybookOCI)
	if (pbRefName != "") == (pbOCI != "") {
		return nil, nil, errors.New("exactly one of playbook/playbookRef or playbookOci must be configured")
	}

	var extraPB *faberv1beta1.Playbook
	if len(cfg.Triggers) > 0 {
		if pbRefName == "" {
			return nil, nil, errors.New("inline automation triggers require a local playbook reference")
		}
		basePB, ok := pbByKey[namespace+"/"+pbRefName]
		if !ok {
			return nil, nil, fmt.Errorf("referenced playbook %q not found", pbRefName)
		}
		cloned := basePB.DeepCopy()
		cloned.Name = pbRefName + "--" + name
		cloned.Spec.Triggers = append(cloned.Spec.Triggers, cfg.Triggers...)
		extraPB = cloned
		pbRefName = cloned.Name
	}

	trustLevel := cfg.Trust
	if trustLevel == "" {
		trustLevel = faberv1beta1.TrustLevelHITL
	}

	toRefs := func(names []string) []faberv1beta1.LocalObjectRef {
		if len(names) == 0 {
			return nil
		}
		out := make([]faberv1beta1.LocalObjectRef, 0, len(names))
		for _, n := range names {
			if trimmed := strings.TrimSpace(n); trimmed != "" {
				out = append(out, faberv1beta1.LocalObjectRef{Name: trimmed})
			}
		}
		return out
	}

	spec := faberv1beta1.AutomationSpec{
		Suspended:      cfg.Suspended,
		Parameters:     cfg.Parameters,
		RepositoryRefs: toRefs(cfg.Repositories),
		Trust:          trustLevel,
		Notify:         toRefs(cfg.Notify),
		ConnectorRefs:  toRefs(cfg.Connectors),
		Overrides:      cfg.Overrides,
	}
	if cfg.Memory != nil {
		spec.Memory = *cfg.Memory
	}
	if pbRefName != "" {
		spec.PlaybookRef = &faberv1beta1.LocalObjectRef{Name: pbRefName}
	} else {
		spec.Playbook = &faberv1beta1.AutomationPlaybookSource{OCI: pbOCI}
	}

	return &faberv1beta1.Automation{
		TypeMeta: metav1.TypeMeta{
			APIVersion: faberv1beta1.GroupVersion.String(),
			Kind:       "Automation",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: spec,
	}, extraPB, nil
}

func validateBundle(bundle *LoadedBundle, secretMap map[string]*corev1.Secret) error {
	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		return fmt.Errorf("standalone: init CEL evaluator: %w", err)
	}

	checkSecretRef := func(ns string, ref *faberv1beta1.SecretKeyRef) error {
		if ref == nil {
			return nil
		}
		sec, ok := secretMap[ns+"/"+ref.Name]
		if !ok {
			return fmt.Errorf("secret %s/%s not found", ns, ref.Name)
		}
		if len(sec.Data[ref.Key]) == 0 {
			return fmt.Errorf("secret %s/%s missing non-empty key %q", ns, ref.Name, ref.Key)
		}
		return nil
	}

	// Validate Connectors.
	connByKey := make(map[string]*faberv1beta1.Connector, len(bundle.Connectors))
	defaultLLMByNS := make(map[string]*faberv1beta1.Connector)
	for _, conn := range bundle.Connectors {
		key := conn.Namespace + "/" + conn.Name
		if _, dup := connByKey[key]; dup {
			return fmt.Errorf("standalone: duplicate connector %q", key)
		}
		if !conn.Spec.Type.IsValid() {
			return fmt.Errorf("standalone: connector %q has unsupported type %q", key, conn.Spec.Type)
		}
		parsed, uErr := url.Parse(strings.TrimSpace(conn.Spec.URL))
		if uErr != nil || parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("standalone: connector %q has invalid url %q", key, conn.Spec.URL)
		}
		if !slices.Contains([]string{"http", "https", "grpc", "grpcs", "oci"}, strings.ToLower(parsed.Scheme)) {
			return fmt.Errorf("standalone: connector %q has unsupported url scheme %q", key, parsed.Scheme)
		}
		if err := checkSecretRef(conn.Namespace, conn.Spec.SecretRef); err != nil {
			return fmt.Errorf("standalone: connector %q: %w", key, err)
		}
		connByKey[key] = conn
		if conn.Spec.Type == faberv1beta1.ConnectorTypeLLM && conn.Spec.Default {
			defaultLLMByNS[conn.Namespace] = conn
		}
	}

	// Validate Repositories.
	repoByKey := make(map[string]*faberv1beta1.Repository, len(bundle.Repositories))
	for _, repo := range bundle.Repositories {
		key := repo.Namespace + "/" + repo.Name
		if _, dup := repoByKey[key]; dup {
			return fmt.Errorf("standalone: duplicate repository %q", key)
		}
		ef := repo.Spec.EffectiveForge()
		if !ef.Provider.IsValid() {
			return fmt.Errorf("standalone: repository %q has unsupported forge provider %q", key, ef.Provider)
		}
		if ef.Owner == "" || ef.Repo == "" {
			return fmt.Errorf("standalone: repository %q requires owner and repo", key)
		}
		if (ef.Provider == faberv1beta1.ForgeProviderGitea || ef.Provider == faberv1beta1.ForgeProviderForgejo) && ef.BaseURL == "" {
			return fmt.Errorf("standalone: repository %q requires baseUrl for provider %s", key, ef.Provider)
		}
		if err := checkSecretRef(repo.Namespace, repo.Spec.Forge.TokenSecretRef); err != nil {
			return fmt.Errorf("standalone: repository %q: %w", key, err)
		}
		repoByKey[key] = repo
	}

	// Validate TrustPolicies.
	tpByKey := make(map[string]*faberv1beta1.TrustPolicy, len(bundle.TrustPolicies))
	for _, tp := range bundle.TrustPolicies {
		key := tp.Namespace + "/" + tp.Name
		if _, dup := tpByKey[key]; dup {
			return fmt.Errorf("standalone: duplicate trustPolicy %q", key)
		}
		if tp.Spec.DefaultCeiling != "" && !tp.Spec.DefaultCeiling.IsValid() {
			return fmt.Errorf("standalone: trustPolicy %q has invalid defaultCeiling %q", key, tp.Spec.DefaultCeiling)
		}
		for i, ac := range tp.Spec.ActionCeilings {
			if !ac.ActionKind.IsValid() || !ac.Ceiling.IsValid() {
				return fmt.Errorf("standalone: trustPolicy %q actionCeilings[%d] is invalid", key, i)
			}
		}
		for i, w := range tp.Spec.ChangeFreeze {
			tz := strings.TrimSpace(w.Timezone)
			if tz == "" {
				tz = "UTC"
			}
			if _, tzErr := time.LoadLocation(tz); tzErr != nil {
				return fmt.Errorf("standalone: trustPolicy %q changeFreeze[%d] invalid timezone %q: %w", key, i, tz, tzErr)
			}
		}
		if tp.Spec.Budgets != nil && strings.TrimSpace(tp.Spec.Budgets.MaxCostUSDPerDay) != "" {
			if val, pErr := strconv.ParseFloat(strings.TrimSpace(tp.Spec.Budgets.MaxCostUSDPerDay), 64); pErr != nil || val < 0 {
				return fmt.Errorf("standalone: trustPolicy %q has invalid budgets.maxCostUsdPerDay %q", key, tp.Spec.Budgets.MaxCostUSDPerDay)
			}
		}
		tpByKey[key] = tp
	}

	// Validate Playbooks.
	pbByKey := make(map[string]*faberv1beta1.Playbook, len(bundle.Playbooks))
	for _, pb := range bundle.Playbooks {
		key := pb.Namespace + "/" + pb.Name
		if _, dup := pbByKey[key]; dup {
			return fmt.Errorf("standalone: duplicate playbook %q", key)
		}
		if strings.TrimSpace(pb.Spec.Prompt) == "" {
			return fmt.Errorf("standalone: playbook %q: spec.prompt is required", key)
		}
		for i, trig := range pb.Spec.Triggers {
			if trig.Cron != nil {
				if _, cErr := trigger.ParseCronSchedule(trig.Cron.Schedule, trig.Cron.TimeZone); cErr != nil {
					return fmt.Errorf("standalone: playbook %q triggers[%d].cron: %w", key, i, cErr)
				}
			}
			if trig.Webhook != nil {
				if strings.TrimSpace(trig.Webhook.Path) == "" {
					return fmt.Errorf("standalone: playbook %q triggers[%d].webhook.path is required", key, i)
				}
				if err := celEval.ValidateMatch(trig.Webhook.Match); err != nil {
					return fmt.Errorf("standalone: playbook %q triggers[%d].webhook.match: %w", key, i, err)
				}
				if err := celEval.ValidateInput(trig.Webhook.Input); err != nil {
					return fmt.Errorf("standalone: playbook %q triggers[%d].webhook.input: %w", key, i, err)
				}
			}
		}
		actionNames := make(map[string]struct{}, len(pb.Spec.Actions))
		for i, act := range pb.Spec.Actions {
			if strings.TrimSpace(act.Name) == "" {
				return fmt.Errorf("standalone: playbook %q actions[%d].name is required", key, i)
			}
			if !act.Kind.IsValid() {
				return fmt.Errorf("standalone: playbook %q action %q has unsupported kind %q", key, act.Name, act.Kind)
			}
			if !act.Ceiling.IsValid() {
				return fmt.Errorf("standalone: playbook %q action %q has invalid ceiling %q", key, act.Name, act.Ceiling)
			}
			if act.Kind == faberv1beta1.ActionKindK8sAction && act.Rollback == nil {
				return fmt.Errorf("standalone: playbook %q action %q requires rollback contract for k8s_action", key, act.Name)
			}
			if act.BlastRadius != nil {
				for _, k := range act.BlastRadius.Kinds {
					if action.IsForbiddenK8sActionKind(k) {
						return fmt.Errorf("standalone: playbook %q action %q forbids blastRadius kind %q", key, act.Name, k)
					}
				}
			}
			actionNames[act.Name] = struct{}{}
		}
		for i, rt := range pb.Spec.Routes {
			if err := celEval.ValidateRouteWhen(rt.When); err != nil {
				return fmt.Errorf("standalone: playbook %q routes[%d].when: %w", key, i, err)
			}
			if !strings.EqualFold(strings.TrimSpace(rt.Action), "noop") {
				if _, ok := actionNames[strings.TrimSpace(rt.Action)]; !ok {
					return fmt.Errorf("standalone: playbook %q routes[%d]: action %q is not declared in spec.actions", key, i, rt.Action)
				}
			}
		}
		pbByKey[key] = pb
	}

	// Validate Automations and cross-references.
	autoByKey := make(map[string]*faberv1beta1.Automation, len(bundle.Automations))
	for _, auto := range bundle.Automations {
		key := auto.Namespace + "/" + auto.Name
		if _, dup := autoByKey[key]; dup {
			return fmt.Errorf("standalone: duplicate automation %q", key)
		}
		if auto.Spec.Trust != "" && !auto.Spec.Trust.IsValid() {
			return fmt.Errorf("standalone: automation %q has invalid trust %q", key, auto.Spec.Trust)
		}
		if auto.Spec.PlaybookRef != nil && strings.TrimSpace(auto.Spec.PlaybookRef.Name) != "" {
			pbKey := auto.Namespace + "/" + strings.TrimSpace(auto.Spec.PlaybookRef.Name)
			if _, ok := pbByKey[pbKey]; !ok {
				return fmt.Errorf("standalone: automation %q references missing playbook %q", key, pbKey)
			}
		} else if auto.Spec.Playbook == nil || strings.TrimSpace(auto.Spec.Playbook.OCI) == "" {
			return fmt.Errorf("standalone: automation %q must reference a playbook", key)
		}
		for _, rref := range auto.Spec.RepositoryRefs {
			rKey := auto.Namespace + "/" + strings.TrimSpace(rref.Name)
			if _, ok := repoByKey[rKey]; !ok {
				return fmt.Errorf("standalone: automation %q references missing repository %q", key, rKey)
			}
		}
		var explicitLLM *faberv1beta1.Connector
		for _, cref := range auto.Spec.ConnectorRefs {
			cKey := auto.Namespace + "/" + strings.TrimSpace(cref.Name)
			conn, ok := connByKey[cKey]
			if !ok {
				return fmt.Errorf("standalone: automation %q references missing connector %q", key, cKey)
			}
			if conn.Spec.Type == faberv1beta1.ConnectorTypeLLM {
				explicitLLM = conn
			}
		}
		for _, nref := range auto.Spec.Notify {
			cKey := auto.Namespace + "/" + strings.TrimSpace(nref.Name)
			if _, ok := connByKey[cKey]; !ok {
				return fmt.Errorf("standalone: automation %q references missing notify connector %q", key, cKey)
			}
		}
		if auto.Spec.Overrides != nil && auto.Spec.Overrides.ModelConnectorRef != nil && strings.TrimSpace(auto.Spec.Overrides.ModelConnectorRef.Name) != "" {
			cKey := auto.Namespace + "/" + strings.TrimSpace(auto.Spec.Overrides.ModelConnectorRef.Name)
			conn, ok := connByKey[cKey]
			if !ok {
				return fmt.Errorf("standalone: automation %q overrides.modelConnectorRef references missing connector %q", key, cKey)
			}
			explicitLLM = conn
		}
		llmConn := explicitLLM
		if llmConn == nil {
			llmConn = defaultLLMByNS[auto.Namespace]
		}
		if llmConn == nil {
			return fmt.Errorf("standalone: automation %q has no llm connector configured (set default: true on an llm connector or bind one in connectors/overrides)", key)
		}
		primaryModel := ""
		if auto.Spec.Overrides != nil {
			primaryModel = strings.TrimSpace(auto.Spec.Overrides.Model)
		}
		if primaryModel == "" && llmConn.Spec.Config != nil {
			primaryModel = strings.TrimSpace(llmConn.Spec.Config["model"])
			if primaryModel == "" {
				primaryModel = strings.TrimSpace(llmConn.Spec.Config["defaultModel"])
			}
		}
		if primaryModel == "" {
			return fmt.Errorf("standalone: automation %q has empty primary model (set overrides.model or config.model on llm connector %q)", key, llmConn.Name)
		}
		autoByKey[key] = auto
	}

	return nil
}

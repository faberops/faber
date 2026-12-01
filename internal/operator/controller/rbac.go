package controller

import (
	"context"
	"fmt"
	"strings"

	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

const reasonMissingRBAC = "MissingRBAC"

// RBACCheckRequest describes one SelfSubjectAccessReview check for an
// Automation's declared Kubernetes read scopes.
type RBACCheckRequest struct {
	Namespace string
	Group     string
	Resource  string
	Verb      string
}

// RBACChecker verifies whether the controller ServiceAccount is permitted to
// perform a Kubernetes API read operation.
type RBACChecker interface {
	Check(ctx context.Context, req RBACCheckRequest) (bool, string, error)
}

// ClientsetRBACChecker implements RBACChecker using SelfSubjectAccessReview.
type ClientsetRBACChecker struct {
	Clientset kubernetes.Interface
}

// NewClientsetRBACChecker constructs an RBACChecker backed by clientset.
func NewClientsetRBACChecker(clientset kubernetes.Interface) *ClientsetRBACChecker {
	if clientset == nil {
		return nil
	}
	return &ClientsetRBACChecker{Clientset: clientset}
}

// Check submits a SelfSubjectAccessReview to the Kubernetes API server.
func (c *ClientsetRBACChecker) Check(ctx context.Context, req RBACCheckRequest) (bool, string, error) {
	if c == nil || c.Clientset == nil {
		return true, "", nil
	}
	ssar := &authzv1.SelfSubjectAccessReview{
		Spec: authzv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authzv1.ResourceAttributes{
				Namespace: strings.TrimSpace(req.Namespace),
				Group:     strings.TrimSpace(req.Group),
				Resource:  strings.TrimSpace(req.Resource),
				Verb:      strings.TrimSpace(req.Verb),
			},
		},
	}
	resp, err := c.Clientset.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, ssar, metav1.CreateOptions{})
	if err != nil {
		return false, "", err
	}
	return resp.Status.Allowed, strings.TrimSpace(resp.Status.Reason), nil
}

type missingRBACError struct {
	msg string
}

func (e *missingRBACError) Error() string {
	return e.msg
}

func checkEffectiveK8sRBAC(
	ctx context.Context,
	checker RBACChecker,
	scopes []faberv1beta1.K8sReadScope,
	namespaces []string,
	watchNamespaces []string,
) error {
	if checker == nil || len(scopes) == 0 {
		return nil
	}

	targetNamespaces := normalizeRBACNamespaces(namespaces, watchNamespaces)

	var missing []string
	seen := make(map[string]struct{})
	for _, sc := range scopes {
		groups := sc.APIGroups
		if len(groups) == 0 {
			groups = []string{""}
		}
		verbs := sc.Verbs
		if len(verbs) == 0 {
			verbs = []string{"get", "list"}
		}
		for _, grp := range groups {
			for _, res := range sc.Resources {
				resName := strings.TrimSpace(res)
				if resName == "" {
					continue
				}
				for _, verb := range verbs {
					verbName := strings.TrimSpace(verb)
					if verbName == "" {
						continue
					}
					for _, ns := range targetNamespaces {
						key := ns + "|" + grp + "|" + resName + "|" + verbName
						if _, dup := seen[key]; dup {
							continue
						}
						seen[key] = struct{}{}

						allowed, reason, err := checker.Check(ctx, RBACCheckRequest{
							Namespace: ns,
							Group:     grp,
							Resource:  resName,
							Verb:      verbName,
						})
						if err != nil {
							return fmt.Errorf("controller: RBAC preflight check (%s %s.%s in %q): %w", verbName, resName, grp, ns, err)
						}
						if !allowed {
							scopeDesc := "cluster-scoped"
							if ns != "" {
								scopeDesc = "namespace " + ns
							}
							grpLabel := grp
							if grpLabel == "" {
								grpLabel = "core"
							}
							entry := fmt.Sprintf("%s %s/%s (%s)", verbName, grpLabel, resName, scopeDesc)
							if reason != "" {
								entry += ": " + reason
							}
							missing = append(missing, entry)
						}
					}
				}
			}
		}
	}

	if len(missing) > 0 {
		return &missingRBACError{
			msg: fmt.Sprintf("controller ServiceAccount lacks required read RBAC for playbook k8sReadScopes: %s", strings.Join(missing, ", ")),
		}
	}
	return nil
}

func normalizeRBACNamespaces(namespaces, watchNamespaces []string) []string {
	var raw []string
	if len(namespaces) > 0 {
		raw = namespaces
	} else if len(watchNamespaces) > 0 {
		raw = watchNamespaces
	}
	if len(raw) == 0 {
		return []string{""}
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, ns := range raw {
		trimmed := strings.TrimSpace(ns)
		if trimmed == "" || trimmed == "*" {
			return []string{""}
		}
		if _, ok := seen[trimmed]; !ok {
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

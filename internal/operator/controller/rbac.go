package controller

import (
	"context"
	"fmt"
	"strings"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/trigger"
)

const reasonMissingRBAC = "MissingRBAC"

// RBACChecker checks whether the controller ServiceAccount is authorized to
// perform a verb on an (apiGroup, resource) tuple, optionally scoped to a
// single namespace (empty namespace checks cluster-wide authorization).
type RBACChecker interface {
	Check(ctx context.Context, namespace, group, resource, verb string) (bool, error)
}

type clientsetRBACChecker struct {
	cs kubernetes.Interface
}

// NewClientsetRBACChecker constructs an RBACChecker backed by Kubernetes
// authorization.k8s.io/v1 SelfSubjectAccessReview calls.
func NewClientsetRBACChecker(cs kubernetes.Interface) RBACChecker {
	if cs == nil {
		return nil
	}
	return &clientsetRBACChecker{cs: cs}
}

func (c *clientsetRBACChecker) Check(ctx context.Context, namespace, group, resource, verb string) (bool, error) {
	ns := strings.TrimSpace(namespace)
	res := strings.TrimSpace(resource)
	sub := ""
	if idx := strings.IndexByte(res, '/'); idx >= 0 {
		sub = res[idx+1:]
		res = res[:idx]
	}
	review := &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace:   ns,
				Group:       strings.TrimSpace(group),
				Resource:    res,
				Subresource: sub,
				Verb:        strings.TrimSpace(verb),
			},
		},
	}
	resp, err := c.cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		if ns != "" {
			return false, fmt.Errorf("selfsubjectaccessreview %s/%s (%s in namespace %s): %w", formatAPIGroup(group), resource, verb, ns, err)
		}
		return false, fmt.Errorf("selfsubjectaccessreview %s/%s (%s): %w", formatAPIGroup(group), resource, verb, err)
	}
	return resp.Status.Allowed, nil
}

type missingRBACError struct {
	missing    []string
	namespaced bool
}

func (e *missingRBACError) Error() string {
	if e.namespaced {
		return fmt.Sprintf(
			"controller ServiceAccount lacks required namespaced RBAC for %s. Grant read-only Role rules in the watched namespace(s)",
			strings.Join(e.missing, ", "),
		)
	}
	return fmt.Sprintf(
		"controller ServiceAccount lacks required cluster RBAC for %s. Grant read-only access via Helm values.rbac.extraClusterRules",
		strings.Join(e.missing, ", "),
	)
}

func checkEffectiveK8sRBAC(ctx context.Context, checker RBACChecker, scopes []faberv1alpha1.K8sToolScope, watchNamespaces []string) error {
	if checker == nil || len(scopes) == 0 {
		return nil
	}
	watched := trigger.NormalizeWatchNamespaces(watchNamespaces)
	type checkKey struct {
		namespace string
		group     string
		resource  string
		verb      string
	}
	seen := make(map[checkKey]struct{})
	var missing []string

	for _, sc := range scopes {
		// Remote cluster scopes are executed against TargetCluster credentials,
		// not the local controller ServiceAccount.
		if cluster := strings.TrimSpace(sc.Cluster); cluster != "" && !strings.EqualFold(cluster, "local") {
			continue
		}
		groups := sc.APIGroups
		if len(groups) == 0 {
			groups = []string{""}
		}
		verbs := sc.Verbs
		if len(verbs) == 0 {
			verbs = []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList}
		}
		targetNamespaces := trigger.NormalizeWatchNamespaces(sc.Namespaces)
		if len(targetNamespaces) == 0 {
			if len(watched) > 0 {
				targetNamespaces = watched
			} else {
				targetNamespaces = []string{""}
			}
		}

		for _, ns := range targetNamespaces {
			for _, g := range groups {
				normGroup := strings.TrimSpace(g)
				for _, r := range sc.Resources {
					normRes := strings.TrimSpace(r)
					if normRes == "" {
						continue
					}
					for _, v := range verbs {
						normVerb := strings.TrimSpace(string(v))
						if normVerb == "" {
							continue
						}
						key := checkKey{namespace: ns, group: normGroup, resource: normRes, verb: normVerb}
						if _, dup := seen[key]; dup {
							continue
						}
						seen[key] = struct{}{}

						allowed, err := checker.Check(ctx, ns, normGroup, normRes, normVerb)
						if err != nil {
							if ns != "" {
								return fmt.Errorf("rbac pre-flight check failed for %s/%s (%s in namespace %s): %w", formatAPIGroup(normGroup), normRes, normVerb, ns, err)
							}
							return fmt.Errorf("rbac pre-flight check failed for %s/%s (%s): %w", formatAPIGroup(normGroup), normRes, normVerb, err)
						}
						if !allowed {
							if ns != "" {
								missing = append(missing, fmt.Sprintf("%s/%s (%s in namespace %s)", formatAPIGroup(normGroup), normRes, normVerb, ns))
							} else {
								missing = append(missing, fmt.Sprintf("%s/%s (%s)", formatAPIGroup(normGroup), normRes, normVerb))
							}
						}
					}
				}
			}
		}
	}
	if len(missing) > 0 {
		return &missingRBACError{
			missing:    missing,
			namespaced: len(watched) > 0,
		}
	}
	return nil
}

func formatAPIGroup(group string) string {
	if strings.TrimSpace(group) == "" {
		return "core"
	}
	return strings.TrimSpace(group)
}

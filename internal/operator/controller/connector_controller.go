package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

const conditionTypeReady = "Ready"

// ConnectorReconciler validates Connector CRs, resolves egress host metadata,
// checks referenced same-namespace Secrets, and updates Connector.status.
type ConnectorReconciler struct {
	client.Client
	SecretWatchNamespace string
	Scheme               *runtime.Scheme
	Logger               *slog.Logger
	Now                  func() time.Time
}

// Reconcile validates one Connector and updates its readiness status.
func (r *ConnectorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var conn faberv1beta1.Connector
	if err := r.Get(ctx, req.NamespacedName, &conn); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := metav1.NewTime(nowFn().UTC())

	host, valErr := r.validateConnector(ctx, &conn)
	conn.Status.ObservedGeneration = conn.Generation
	conn.Status.ResolvedHost = host
	conn.Status.LastCheckedAt = &now

	var secretErr *secretRefError
	secretUnavailable := errors.As(valErr, &secretErr)
	if valErr != nil {
		conn.Status.Ready = false
		reason := "ValidationFailed"
		if secretUnavailable {
			reason = reasonSecretUnavailable
		}
		meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: conn.Generation,
			Reason:             reason,
			Message:            valErr.Error(),
		})
	} else {
		conn.Status.Ready = true
		meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: conn.Generation,
			Reason:             "Reconciled",
			Message:            fmt.Sprintf("Connector (%s) validated", conn.Spec.Type),
		})
	}

	if err := r.Status().Update(ctx, &conn); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "Connector", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update Connector status: %w", err)
	}
	if secretUnavailable || (conn.Spec.SecretRef != nil && conn.Namespace != r.SecretWatchNamespace) {
		return ctrl.Result{RequeueAfter: secretRecheckDelay(conn.Status.Conditions, now.Time)}, nil
	}
	return ctrl.Result{}, nil
}

func (r *ConnectorReconciler) validateConnector(ctx context.Context, conn *faberv1beta1.Connector) (string, error) {
	if !conn.Spec.Type.IsValid() {
		return "", fmt.Errorf("unsupported connector type %q", conn.Spec.Type)
	}
	host, err := validateConnectorURL(conn.Spec.URL)
	if err != nil {
		return "", fmt.Errorf("spec.url: %w", err)
	}
	if conn.Spec.SecretRef != nil {
		if err := checkSecretKey(ctx, r.Client, conn.Namespace, *conn.Spec.SecretRef); err != nil {
			return host, fmt.Errorf("spec.secretRef: %w", &secretRefError{err})
		}
	}
	switch conn.Spec.Type {
	case faberv1beta1.ConnectorTypeLLM:
		if conn.Spec.Config != nil {
			if proto := strings.TrimSpace(conn.Spec.Config["protocol"]); proto != "" {
				if err := validateModelProtocol(proto); err != nil {
					return host, fmt.Errorf("spec.config.protocol: %w", err)
				}
			}
		}
	case faberv1beta1.ConnectorTypeMatrix:
		roomID := ""
		if conn.Spec.Config != nil {
			roomID = strings.TrimSpace(conn.Spec.Config["roomId"])
		}
		if roomID == "" {
			return host, errors.New("matrix connector requires spec.config.roomId")
		}
	case faberv1beta1.ConnectorTypeDatasource:
		if err := validateHTTPURL(conn.Spec.URL); err != nil {
			return host, fmt.Errorf("spec.url: datasource connector: %w", err)
		}
		if conn.Spec.Config != nil {
			if kind := strings.TrimSpace(conn.Spec.Config["kind"]); kind != "" {
				if err := validateDatasourceKind(kind); err != nil {
					return host, fmt.Errorf("spec.config.kind: %w", err)
				}
			}
		}
	}
	return host, nil
}

// SetupWithManager registers ConnectorReconciler with the controller manager.
func (r *ConnectorReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&faberv1beta1.Connector{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))
	if r.SecretWatchNamespace != "" {
		b.WatchesMetadata(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.requestsForSecret))
	}
	return b.Complete(r)
}

func (r *ConnectorReconciler) requestsForSecret(ctx context.Context, secret client.Object) []ctrl.Request {
	var list faberv1beta1.ConnectorList
	namespace := secret.GetNamespace()
	if namespace != r.SecretWatchNamespace {
		return nil
	}
	if err := r.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		if r.Logger != nil {
			r.Logger.Warn("list connectors for Secret watch failed")
		}
		return nil
	}
	var requests []ctrl.Request
	for _, obj := range list.Items {
		if obj.Spec.SecretRef != nil && obj.Spec.SecretRef.Name == secret.GetName() {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&obj)})
		}
	}
	return requests
}

func validateConnectorURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("url is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid url: %w", err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "grpc", "grpcs", "oci":
	default:
		return "", fmt.Errorf("unsupported url scheme %q", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", errors.New("url host is required")
	}
	host := parsed.Host
	if len(host) > 256 {
		host = host[:256]
	}
	return host, nil
}

func validateHTTPURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("url is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("url scheme must be http or https, got %q", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return errors.New("url host is required")
	}
	return nil
}

func validateModelProtocol(protocol string) error {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "", "openai", "openai-responses", "openai-chat", "anthropic", "anthropic-messages",
		"bedrock", "aws-bedrock", "bedrock-converse":
		return nil
	default:
		return fmt.Errorf("unsupported model protocol %q", protocol)
	}
}

func validateDatasourceKind(kind string) error {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", "github-releases", "github-tags", "helm-index", "grafana-dashboards", "custom.grafana-dashboards", "talos-factory", "custom.talos-factory", "pypi":
		return nil
	default:
		return fmt.Errorf("unsupported datasource kind %q", kind)
	}
}

const reasonSecretUnavailable = "SecretUnavailable"

type secretRefError struct{ cause error }

func (e *secretRefError) Error() string { return e.cause.Error() }
func (e *secretRefError) Unwrap() error { return e.cause }

func secretRecheckDelay(conditions []metav1.Condition, now time.Time) time.Duration {
	const maxDelay = 5 * time.Minute
	ready := meta.FindStatusCondition(conditions, conditionTypeReady)
	if ready == nil || ready.Reason != reasonSecretUnavailable {
		return maxDelay
	}
	delay := 10 * time.Second
	for elapsed := now.Sub(ready.LastTransitionTime.Time); elapsed >= delay && delay < maxDelay; elapsed -= delay {
		delay *= 2
	}
	return min(delay, maxDelay)
}

func checkSecretKey(ctx context.Context, reader client.Reader, namespace string, ref faberv1beta1.SecretKeyRef) error {
	if strings.TrimSpace(ref.Name) == "" {
		return errors.New("secret name is required")
	}
	if strings.TrimSpace(ref.Key) == "" {
		return errors.New("secret key is required")
	}
	if reader == nil {
		return errors.New("kubernetes reader is required")
	}
	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &sec); err != nil {
		return fmt.Errorf("secret %s/%s: %w", namespace, ref.Name, err)
	}
	val, ok := sec.Data[ref.Key]
	if !ok || len(strings.TrimSpace(string(val))) == 0 {
		return fmt.Errorf("secret %s/%s missing non-empty key %q", namespace, ref.Name, ref.Key)
	}
	return nil
}

func handleStatusConflict(err error, logger *slog.Logger, kind string, req ctrl.Request) (ctrl.Result, bool) {
	if err == nil || !apierrors.IsConflict(err) {
		return ctrl.Result{}, false
	}
	if logger != nil {
		logger.Debug("requeueing after status update conflict",
			slog.String("kind", kind),
			slog.String("namespace", req.Namespace),
			slog.String("name", req.Name),
		)
	}
	return ctrl.Result{RequeueAfter: time.Second}, true
}

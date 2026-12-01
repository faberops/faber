package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
)

const (
	// DefaultWebhookSinkName is the name assigned to the controller-level default webhook sink.
	DefaultWebhookSinkName = "default-webhook"
	// DefaultMatrixSinkName is the name assigned to the controller-level default Matrix sink.
	DefaultMatrixSinkName = "default-matrix"
)

// DefaultSinksConfig configures optional controller-level fallback sinks so
// operators receive cluster-wide approval and circuit-breaker alerts without
// repeating notification blocks on every MaintenancePolicy.
type DefaultSinksConfig struct {
	WebhookURL        string
	WebhookHMACSecret string
	MatrixHomeserver  string
	MatrixRoomID      string
	MatrixAccessToken string
}

// RouterConfig configures a multi-target notification Router.
type RouterConfig struct {
	K8sReader  client.Reader
	HTTPClient *http.Client
	PublicURL  string
	Defaults   DefaultSinksConfig
	Metrics    *observability.Metrics
	Logger     *slog.Logger
	Now        func() time.Time
}

// Router resolves CRD NotificationTargets, Kubernetes Secrets and controller
// defaults, dispatches notifications across matching sinks and records metrics.
type Router struct {
	k8sReader    client.Reader
	httpClient   *http.Client
	publicURL    string
	defaultSinks []Sink
	metrics      *observability.Metrics
	logger       *slog.Logger
	now          func() time.Time
}

// NewRouter constructs a notification Router with any configured controller defaults.
func NewRouter(cfg RouterConfig) (*Router, error) {
	pubURL := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	if pubURL == "" {
		pubURL = DefaultPublicURL
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var defaults []Sink
	if url := strings.TrimSpace(cfg.Defaults.WebhookURL); url != "" {
		sink, err := NewWebhookSink(WebhookConfig{
			Name:       DefaultWebhookSinkName,
			URL:        url,
			HMACSecret: cfg.Defaults.WebhookHMACSecret,
			HTTPClient: cfg.HTTPClient,
		})
		if err != nil {
			return nil, err
		}
		defaults = append(defaults, sink)
	}
	if hs := strings.TrimSpace(cfg.Defaults.MatrixHomeserver); hs != "" ||
		strings.TrimSpace(cfg.Defaults.MatrixRoomID) != "" ||
		strings.TrimSpace(cfg.Defaults.MatrixAccessToken) != "" {
		sink, err := NewMatrixSink(MatrixConfig{
			Name:          DefaultMatrixSinkName,
			HomeserverURL: cfg.Defaults.MatrixHomeserver,
			RoomID:        cfg.Defaults.MatrixRoomID,
			AccessToken:   cfg.Defaults.MatrixAccessToken,
			HTTPClient:    cfg.HTTPClient,
		})
		if err != nil {
			return nil, err
		}
		defaults = append(defaults, sink)
	}

	return &Router{
		k8sReader:    cfg.K8sReader,
		httpClient:   cfg.HTTPClient,
		publicURL:    pubURL,
		defaultSinks: defaults,
		metrics:      cfg.Metrics,
		logger:       logger,
		now:          nowFn,
	}, nil
}

// PublicURL returns the configured external base URL used for run deep links.
func (r *Router) PublicURL() string {
	return r.publicURL
}

// HasDefaultSinks reports whether any controller-level default sink is configured.
func (r *Router) HasDefaultSinks() bool {
	return len(r.defaultSinks) > 0
}

// NotifyEvent dispatches a lifecycle notification (waiting_approval, circuit_open,
// pr_opened or failed) to every matching CRD target on policy plus controller
// defaults for cluster-wide operator alerts (waiting_approval, circuit_open).
func (r *Router) NotifyEvent(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy, msg Notification) error {
	msg = r.normalizeNotification(msg, policy)

	var (
		namespace string
		targets   []faberv1alpha1.NotificationTarget
	)
	if policy != nil {
		namespace = policy.Namespace
		targets = policy.Spec.Notifications
	}

	var errs []error
	for _, target := range targets {
		if !targetSubscribesEvent(target, msg.Event) {
			continue
		}
		sink, err := r.buildTargetSink(ctx, namespace, target)
		if err != nil {
			r.recordDelivery(msg.Policy, targetLabel(target), msg.Event, err)
			errs = append(errs, err)
			continue
		}
		sendErr := sink.Send(ctx, msg)
		r.recordDelivery(msg.Policy, sink.Name(), msg.Event, sendErr)
		if sendErr != nil {
			errs = append(errs, sendErr)
		}
	}

	if isDefaultAlertEvent(msg.Event) {
		for _, sink := range r.defaultSinks {
			sendErr := sink.Send(ctx, msg)
			r.recordDelivery(msg.Policy, sink.Name(), msg.Event, sendErr)
			if sendErr != nil {
				errs = append(errs, sendErr)
			}
		}
	}

	return errors.Join(errs...)
}

// NotifyRoute dispatches a Notify route rule targeting either a named
// MaintenancePolicy.spec.notifications entry, a controller default sink name,
// a direct HTTP(S) webhook URL, or (when target is empty) all targets subscribed
// to notify plus controller defaults.
func (r *Router) NotifyRoute(
	ctx context.Context,
	namespace string,
	targets []faberv1alpha1.NotificationTarget,
	targetName string,
	ruleName string,
	msg Notification,
) error {
	if msg.Event == "" {
		msg.Event = EventNotify
	}
	if ruleName != "" {
		if msg.Details == nil {
			msg.Details = map[string]any{}
		}
		if _, exists := msg.Details["ruleName"]; !exists {
			msg.Details["ruleName"] = ruleName
		}
	}
	msg = r.normalizeNotification(msg, nil)
	trimmedTarget := strings.TrimSpace(targetName)

	// 1. Direct HTTP(S) URL target.
	if strings.HasPrefix(trimmedTarget, "http://") || strings.HasPrefix(trimmedTarget, "https://") {
		sink, err := NewWebhookSink(WebhookConfig{
			Name:       string(faberv1alpha1.NotificationTargetWebhook),
			URL:        trimmedTarget,
			HTTPClient: r.httpClient,
		})
		if err != nil {
			r.recordDelivery(msg.Policy, string(faberv1alpha1.NotificationTargetWebhook), msg.Event, err)
			return err
		}
		sendErr := sink.Send(ctx, msg)
		r.recordDelivery(msg.Policy, sink.Name(), msg.Event, sendErr)
		return sendErr
	}

	// 2. Named target in policy.Spec.Notifications.
	if trimmedTarget != "" {
		for _, t := range targets {
			if t.Name == trimmedTarget {
				sink, err := r.buildTargetSink(ctx, namespace, t)
				if err != nil {
					r.recordDelivery(msg.Policy, targetLabel(t), msg.Event, err)
					return err
				}
				sendErr := sink.Send(ctx, msg)
				r.recordDelivery(msg.Policy, sink.Name(), msg.Event, sendErr)
				return sendErr
			}
		}
		// 3. Named controller-level default sink.
		for _, sink := range r.defaultSinks {
			if sink.Name() == trimmedTarget {
				sendErr := sink.Send(ctx, msg)
				r.recordDelivery(msg.Policy, sink.Name(), msg.Event, sendErr)
				return sendErr
			}
		}
		err := fmt.Errorf("notify: target %q not found on policy %q", trimmedTarget, msg.Policy)
		r.recordDelivery(msg.Policy, trimmedTarget, msg.Event, err)
		return err
	}

	// 4. Empty target: fan out to policy targets subscribed to "notify", or defaults if none matched.
	var errs []error
	matched := 0
	for _, t := range targets {
		if !targetSubscribesEvent(t, EventNotify) {
			continue
		}
		matched++
		sink, err := r.buildTargetSink(ctx, namespace, t)
		if err != nil {
			r.recordDelivery(msg.Policy, targetLabel(t), msg.Event, err)
			errs = append(errs, err)
			continue
		}
		sendErr := sink.Send(ctx, msg)
		r.recordDelivery(msg.Policy, sink.Name(), msg.Event, sendErr)
		if sendErr != nil {
			errs = append(errs, sendErr)
		}
	}
	if matched == 0 {
		for _, sink := range r.defaultSinks {
			sendErr := sink.Send(ctx, msg)
			r.recordDelivery(msg.Policy, sink.Name(), msg.Event, sendErr)
			if sendErr != nil {
				errs = append(errs, sendErr)
			}
		}
	}
	return errors.Join(errs...)
}

func (r *Router) normalizeNotification(msg Notification, policy *faberv1alpha1.MaintenancePolicy) Notification {
	if msg.Policy == "" && policy != nil {
		msg.Policy = policy.Name
	}
	if msg.Timestamp.IsZero() {
		msg.Timestamp = r.now().UTC()
	}
	if msg.RunURL == "" {
		msg.RunURL = BuildRunURL(r.publicURL, msg.RunID)
	}
	return msg
}

func (r *Router) buildTargetSink(ctx context.Context, namespace string, target faberv1alpha1.NotificationTarget) (Sink, error) {
	secretVal, err := r.resolveSecret(ctx, namespace, target.SecretRef)
	if err != nil {
		return nil, fmt.Errorf("notify: resolve secret for sink %q: %w", targetLabel(target), err)
	}

	switch target.Type {
	case faberv1alpha1.NotificationTargetWebhook:
		cfg := WebhookConfig{
			Name:       target.Name,
			URL:        target.URL,
			HTTPClient: r.httpClient,
		}
		if secretVal != "" {
			if target.AuthMode == faberv1alpha1.WebhookAuthModeBearer {
				cfg.BearerToken = secretVal
			} else {
				cfg.HMACSecret = secretVal
			}
		}
		return NewWebhookSink(cfg)

	case faberv1alpha1.NotificationTargetMatrix:
		return NewMatrixSink(MatrixConfig{
			Name:          target.Name,
			HomeserverURL: target.URL,
			RoomID:        target.RoomID,
			AccessToken:   secretVal,
			HTTPClient:    r.httpClient,
		})

	case faberv1alpha1.NotificationTargetSlack,
		faberv1alpha1.NotificationTargetDiscord,
		faberv1alpha1.NotificationTargetApprise:
		endpoint := strings.TrimSpace(target.URL)
		bearer := ""
		if endpoint == "" && secretVal != "" {
			endpoint = secretVal
		} else if secretVal != "" {
			bearer = secretVal
		}
		return NewChatSink(ChatConfig{
			Name:        target.Name,
			Type:        target.Type,
			URL:         endpoint,
			BearerToken: bearer,
			HTTPClient:  r.httpClient,
		})

	default:
		return nil, fmt.Errorf("notify: unsupported notification target type %q for sink %q", target.Type, targetLabel(target))
	}
}

func (r *Router) resolveSecret(ctx context.Context, namespace string, ref *faberv1alpha1.SecretKeyRef) (string, error) {
	if ref == nil {
		return "", nil
	}
	if r.k8sReader == nil {
		return "", fmt.Errorf("kubernetes reader is required to read secret %s/%s", namespace, ref.Name)
	}
	var sec corev1.Secret
	if err := r.k8sReader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &sec); err != nil {
		return "", fmt.Errorf("get secret %s/%s: %w", namespace, ref.Name, err)
	}
	raw, ok := sec.Data[ref.Key]
	if !ok || len(raw) == 0 {
		return "", fmt.Errorf("secret %s/%s missing key %q", namespace, ref.Name, ref.Key)
	}
	val := strings.TrimSpace(string(raw))
	if val == "" {
		return "", fmt.Errorf("secret %s/%s key %q is empty", namespace, ref.Name, ref.Key)
	}
	return val, nil
}

func (r *Router) recordDelivery(policyName, sinkName, event string, err error) {
	status := observability.NotificationStatusSent
	if err != nil {
		status = observability.NotificationStatusFailed
		r.logger.Warn("notification delivery failed",
			slog.String("policy", policyName),
			slog.String("sink", sinkName),
			slog.String("event", event),
			slog.String("error", err.Error()),
		)
	} else {
		r.logger.Info("notification delivered",
			slog.String("policy", policyName),
			slog.String("sink", sinkName),
			slog.String("event", event),
		)
	}
	if r.metrics != nil {
		r.metrics.IncNotification(policyName, sinkName, event, status)
	}
}

func targetSubscribesEvent(target faberv1alpha1.NotificationTarget, event string) bool {
	for _, ev := range target.Events {
		if string(ev) == event {
			return true
		}
	}
	return false
}

func isDefaultAlertEvent(event string) bool {
	return event == EventWaitingApproval || event == EventCircuitOpen
}

func targetLabel(target faberv1alpha1.NotificationTarget) string {
	if name := strings.TrimSpace(target.Name); name != "" {
		return name
	}
	return string(target.Type)
}

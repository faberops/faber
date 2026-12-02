package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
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
// repeating notification Connectors on every Automation.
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

// Router resolves 2-layer v1beta1 notification Connectors (explicit Automation.spec.notify
// refs, else namespace default notify Connectors), Kubernetes Secrets, and controller
// defaults, dispatches notifications across matching sinks, and records metrics.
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
	if endpoint := strings.TrimSpace(cfg.Defaults.WebhookURL); endpoint != "" {
		sink, err := NewWebhookSink(WebhookConfig{
			Name:       DefaultWebhookSinkName,
			URL:        endpoint,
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

// HasDefaultSinks reports whether any controller-level default sink is configured.
func (r *Router) HasDefaultSinks() bool {
	return len(r.defaultSinks) > 0
}

// ResolveConnectors resolves the 2-layer v1beta1 notification Connectors for auto:
// Layer 1: explicit auto.Spec.Notify Connector references.
// Layer 2: namespace default Connectors advertising the notify capability.
func (r *Router) ResolveConnectors(ctx context.Context, auto *faberv1beta1.Automation) ([]faberv1beta1.Connector, error) {
	if auto == nil || r.k8sReader == nil {
		return nil, nil
	}
	if len(auto.Spec.Notify) > 0 {
		out := make([]faberv1beta1.Connector, 0, len(auto.Spec.Notify))
		for _, ref := range auto.Spec.Notify {
			name := strings.TrimSpace(ref.Name)
			if name == "" {
				continue
			}
			var conn faberv1beta1.Connector
			if err := r.k8sReader.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: name}, &conn); err != nil {
				return nil, fmt.Errorf("notify: get Connector %s/%s: %w", auto.Namespace, name, err)
			}
			out = append(out, conn)
		}
		return out, nil
	}

	var list faberv1beta1.ConnectorList
	if err := r.k8sReader.List(ctx, &list, client.InNamespace(auto.Namespace)); err != nil {
		return nil, fmt.Errorf("notify: list Connectors in %s: %w", auto.Namespace, err)
	}
	var defaults []faberv1beta1.Connector
	for _, conn := range list.Items {
		if !conn.Spec.Default {
			continue
		}
		if slices.Contains(conn.Spec.EffectiveCapabilities(), faberv1beta1.ConnectorCapabilityNotify) {
			defaults = append(defaults, conn)
		}
	}
	return defaults, nil
}

// NotifyEvent dispatches a lifecycle notification (waiting_approval, circuit_open,
// pr_opened, or failed) to every matching Connector resolved for auto (explicit
// Automation.spec.notify else namespace default notify Connectors) plus controller
// defaults for cluster-wide operator alerts (waiting_approval, circuit_open).
func (r *Router) NotifyEvent(ctx context.Context, auto *faberv1beta1.Automation, connectors []faberv1beta1.Connector, msg Notification) error {
	msg = r.normalizeNotification(msg, auto)

	resolved := connectors
	var errs []error
	if len(resolved) == 0 && auto != nil && r.k8sReader != nil {
		var err error
		resolved, err = r.ResolveConnectors(ctx, auto)
		if err != nil {
			errs = append(errs, err)
		}
	}

	for _, conn := range resolved {
		if !slices.Contains(conn.Spec.EffectiveCapabilities(), faberv1beta1.ConnectorCapabilityNotify) {
			continue
		}
		if !connectorSubscribesEvent(conn, msg.Event) {
			continue
		}
		sink, err := r.buildConnectorSink(ctx, conn)
		if err != nil {
			r.recordDelivery(msg.Policy, conn.Name, msg.Event, err)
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

// NotifyRoute dispatches a notify Playbook route targeting either a named Connector,
// a controller default sink name, a direct HTTP(S) webhook URL, or (when target is empty)
// all resolved notify Connectors plus controller defaults.
func (r *Router) NotifyRoute(
	ctx context.Context,
	connectors []faberv1beta1.Connector,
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
			Name:       string(SinkTypeWebhook),
			URL:        trimmedTarget,
			HTTPClient: r.httpClient,
		})
		if err != nil {
			r.recordDelivery(msg.Policy, string(SinkTypeWebhook), msg.Event, err)
			return err
		}
		sendErr := sink.Send(ctx, msg)
		r.recordDelivery(msg.Policy, sink.Name(), msg.Event, sendErr)
		return sendErr
	}

	// 2. Named Connector.
	if trimmedTarget != "" {
		for _, conn := range connectors {
			if conn.Name == trimmedTarget {
				sink, err := r.buildConnectorSink(ctx, conn)
				if err != nil {
					r.recordDelivery(msg.Policy, conn.Name, msg.Event, err)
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
		err := fmt.Errorf("notify: target %q not found on automation %q", trimmedTarget, msg.Policy)
		r.recordDelivery(msg.Policy, trimmedTarget, msg.Event, err)
		return err
	}

	// 4. Empty target: fan out to notify Connectors subscribed to "notify", or defaults if none matched.
	var errs []error
	matched := 0
	for _, conn := range connectors {
		if !slices.Contains(conn.Spec.EffectiveCapabilities(), faberv1beta1.ConnectorCapabilityNotify) {
			continue
		}
		if !connectorSubscribesEvent(conn, EventNotify) {
			continue
		}
		matched++
		sink, err := r.buildConnectorSink(ctx, conn)
		if err != nil {
			r.recordDelivery(msg.Policy, conn.Name, msg.Event, err)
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

func (r *Router) normalizeNotification(msg Notification, auto *faberv1beta1.Automation) Notification {
	if msg.Policy == "" && auto != nil {
		msg.Policy = auto.Name
	}
	if msg.Timestamp.IsZero() {
		msg.Timestamp = r.now().UTC()
	}
	if msg.RunURL == "" {
		msg.RunURL = BuildRunURL(r.publicURL, msg.RunID)
	}
	return msg
}

func (r *Router) buildConnectorSink(ctx context.Context, conn faberv1beta1.Connector) (Sink, error) {
	secretVal, err := r.resolveSecret(ctx, conn.Namespace, conn.Spec.SecretRef)
	if err != nil {
		return nil, fmt.Errorf("notify: resolve secret for connector %q: %w", conn.Name, err)
	}

	driver := ""
	authMode := ""
	roomID := ""
	if conn.Spec.Config != nil {
		driver = strings.ToLower(strings.TrimSpace(conn.Spec.Config["driver"]))
		authMode = strings.ToLower(strings.TrimSpace(conn.Spec.Config["authMode"]))
		roomID = strings.TrimSpace(conn.Spec.Config["roomId"])
	}

	switch conn.Spec.Type {
	case faberv1beta1.ConnectorTypeMatrix:
		return NewMatrixSink(MatrixConfig{
			Name:          conn.Name,
			HomeserverURL: conn.Spec.URL,
			RoomID:        roomID,
			AccessToken:   secretVal,
			HTTPClient:    r.httpClient,
		})

	case faberv1beta1.ConnectorTypeSlack:
		return NewChatSink(ChatConfig{
			Name:        conn.Name,
			Type:        SinkTypeSlack,
			URL:         strings.TrimSpace(conn.Spec.URL),
			BearerToken: secretVal,
			HTTPClient:  r.httpClient,
		})

	case faberv1beta1.ConnectorTypeWebhook:
		if driver == string(SinkTypeDiscord) || driver == string(SinkTypeApprise) {
			return NewChatSink(ChatConfig{
				Name:        conn.Name,
				Type:        SinkType(driver),
				URL:         strings.TrimSpace(conn.Spec.URL),
				BearerToken: secretVal,
				HTTPClient:  r.httpClient,
			})
		}
		cfg := WebhookConfig{
			Name:       conn.Name,
			URL:        conn.Spec.URL,
			HTTPClient: r.httpClient,
		}
		if secretVal != "" {
			if authMode == "bearer" {
				cfg.BearerToken = secretVal
			} else {
				cfg.HMACSecret = secretVal
			}
		}
		return NewWebhookSink(cfg)

	default:
		return nil, fmt.Errorf("notify: unsupported notification connector type %q for connector %q", conn.Spec.Type, conn.Name)
	}
}

func (r *Router) resolveSecret(ctx context.Context, namespace string, ref *faberv1beta1.SecretKeyRef) (string, error) {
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

func connectorSubscribesEvent(conn faberv1beta1.Connector, event string) bool {
	if conn.Spec.Config == nil {
		return true
	}
	raw := strings.TrimSpace(conn.Spec.Config["events"])
	if raw == "" {
		return true
	}
	for _, part := range strings.Split(raw, ",") {
		if strings.EqualFold(strings.TrimSpace(part), event) {
			return true
		}
	}
	return false
}

func isDefaultAlertEvent(event string) bool {
	return event == EventWaitingApproval || event == EventCircuitOpen
}

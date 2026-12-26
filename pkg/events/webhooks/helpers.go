package webhooks

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

const defaultWebhookBodyLimit int64 = 1 << 20

func PresentedToken(r *http.Request, tokenHeader ...string) string {
	headerName := ""
	if len(tokenHeader) > 0 {
		headerName = strings.TrimSpace(tokenHeader[0])
	}
	if headerName != "" {
		presented := strings.TrimSpace(r.Header.Get(headerName))
		if strings.EqualFold(headerName, "Authorization") && strings.HasPrefix(strings.ToLower(presented), "bearer ") {
			return strings.TrimSpace(presented[len("bearer "):])
		}
		return presented
	}

	presented := ""
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		presented = strings.TrimSpace(auth[len("bearer "):])
	}
	if presented == "" {
		presented = strings.TrimSpace(r.Header.Get("X-WEBHOOK-TOKEN"))
	}
	return presented
}

func TokenHash(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func ValidTokenHash(r *http.Request, hash string, tokenHeader ...string) bool {
	hash = strings.TrimSpace(hash)
	token := PresentedToken(r, tokenHeader...)
	if hash == "" || token == "" {
		return false
	}
	actual := TokenHash(token)
	return subtle.ConstantTimeCompare([]byte(actual), []byte(hash)) == 1
}

func ReadBody(r *http.Request, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = defaultWebhookBodyLimit
	}
	reader := io.LimitReader(r.Body, limit+1)
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, domain.ErrBodyTooLarge
	}
	return data, nil
}

func ValidateExternalTopic(topic string) error {
	if err := events.ValidateTopicName(topic); err != nil {
		return err
	}
	if !strings.HasPrefix(topic, "webhook.") {
		return fmt.Errorf("webhook topic must use webhook.* prefix")
	}
	return nil
}

func ProviderFromTopic(topic string) string {
	parts := strings.Split(topic, ".")
	if len(parts) >= 2 && parts[0] == "webhook" {
		return strings.TrimSpace(parts[1])
	}
	return ""
}

func IntentFromBody(body map[string]any) string {
	if value, ok := body["intent"].(string); ok && strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return "notification"
}

// ExtractCorrelationID resolves an inbound webhook's correlation ID.
//
// X-Correlation-ID takes priority and is validated strictly: multiple non-empty
// header values or a value failing events.ValidateCorrelationID returns an
// error. Only when X-Correlation-ID is absent or blank does it fall back to the
// top-level JSON body's correlation_id then correlationId fields, silently
// ignoring non-string or invalid body values so business payloads never cause
// HTTP 400 rejections.
func ExtractCorrelationID(r *http.Request, body map[string]any) (string, error) {
	if r != nil {
		var headerValues []string
		for _, raw := range r.Header.Values("X-Correlation-ID") {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				headerValues = append(headerValues, trimmed)
			}
		}
		if len(headerValues) > 1 {
			return "", fmt.Errorf("multiple X-Correlation-ID headers are not allowed")
		}
		if len(headerValues) == 1 {
			validated, err := events.ValidateCorrelationID(headerValues[0])
			if err != nil {
				return "", fmt.Errorf("X-Correlation-ID: %w", err)
			}
			return validated, nil
		}
	}
	for _, key := range []string{"correlation_id", "correlationId"} {
		value, ok := body[key].(string)
		if !ok {
			continue
		}
		if validated, err := events.ValidateCorrelationID(value); err == nil && validated != "" {
			return validated, nil
		}
	}
	return "", nil
}

func ExtractIdempotencyKey(r *http.Request) string {
	if value := strings.TrimSpace(r.Header.Get("Idempotency-Key")); value != "" {
		return value
	}
	if value := ExtractDeliveryID(r); value != "" {
		return value
	}
	return strings.TrimSpace(r.Header.Get("X-Request-ID"))
}

func ExtractDeliveryID(r *http.Request) string {
	for _, key := range []string{"X-GitHub-Delivery", "X-Gitlab-Event-UUID", "X-Request-ID"} {
		if value := strings.TrimSpace(r.Header.Get(key)); value != "" {
			return value
		}
	}
	return ""
}

func SanitizeHeaders(headers http.Header) map[string]string {
	allowed := map[string]struct{}{
		"content-type":        {},
		"user-agent":          {},
		"x-request-id":        {},
		"x-correlation-id":    {},
		"x-github-event":      {},
		"x-github-delivery":   {},
		"x-gitlab-event":      {},
		"x-hub-signature-256": {},
	}
	out := make(map[string]string)
	for key, values := range headers {
		lower := strings.ToLower(strings.TrimSpace(key))
		if _, ok := allowed[lower]; !ok || len(values) == 0 {
			continue
		}
		out[lower] = strings.Join(values, ",")
	}
	return out
}

func webhookPayloadHeaders(r *http.Request) map[string]string {
	out := SanitizeHeaders(r.Header)
	for _, header := range domain.TrustedHeadersFromContext(r.Context()) {
		name := strings.ToLower(strings.TrimSpace(header.Name))
		if !strings.HasPrefix(name, "x-mpi-") {
			continue
		}
		value := strings.TrimSpace(header.Value)
		if existing := out[name]; existing != "" {
			out[name] = existing + "," + value
			continue
		}
		out[name] = value
	}
	return out
}

// WebhookPayloadRequest describes the event metadata BuildPayload assembles
// alongside the inbound HTTP request into a delivery payload.
type WebhookPayloadRequest struct {
	EventID        string
	Sequence       int64
	Topic          string
	CorrelationID  string
	IdempotencyKey string
	Source         domain.WebhookSource
	Body           map[string]any
}

func BuildPayload(r *http.Request, req WebhookPayloadRequest) map[string]any {
	payload := map[string]any{
		"eventId":        req.EventID,
		"sequence":       req.Sequence,
		"source":         domain.TopicEventSourceWebhook,
		"provider":       firstNonEmpty(req.Source.Provider, ProviderFromTopic(req.Topic)),
		"intent":         IntentFromBody(req.Body),
		"method":         r.Method,
		"path":           r.URL.Path,
		"topic":          req.Topic,
		"correlationId":  req.CorrelationID,
		"idempotencyKey": req.IdempotencyKey,
		"deliveryId":     ExtractDeliveryID(r),
		"remoteAddr":     r.RemoteAddr,
		"headers":        webhookPayloadHeaders(r),
		"query":          QueryValuesToMap(r),
		"body":           req.Body,
	}
	if req.Source.ID != "" {
		payload["webhookSourceId"] = req.Source.ID
	}
	return payload
}

func QueryValuesToMap(r *http.Request) map[string]any {
	out := make(map[string]any)
	for key, values := range r.URL.Query() {
		if len(values) == 1 {
			out[key] = values[0]
			continue
		}
		out[key] = append([]string(nil), values...)
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

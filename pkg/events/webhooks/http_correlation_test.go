package webhooks

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestWebhookCorrelationIDIngress(t *testing.T) {
	const generatedEventID = "evt_generated_1"
	maxValid := strings.Repeat("a", 128)
	tooLong := strings.Repeat("a", 129)

	tests := []struct {
		name              string
		authToken         string
		correlationHeader []string
		body              string
		wantStatus        int
		wantCorrelationID string
		wantStoredEvents  int
	}{
		{
			name:              "valid X-Correlation-ID header takes priority over body fields",
			authToken:         "token",
			correlationHeader: []string{"  hdr:corr/1@v2._-  "},
			body:              `{"correlation_id":"body-snake","correlationId":"body-camel"}`,
			wantStatus:        http.StatusAccepted,
			wantCorrelationID: "hdr:corr/1@v2._-",
			wantStoredEvents:  1,
		},
		{
			name:              "max length 128 X-Correlation-ID header is accepted",
			authToken:         "token",
			correlationHeader: []string{maxValid},
			body:              `{"intent":"push"}`,
			wantStatus:        http.StatusAccepted,
			wantCorrelationID: maxValid,
			wantStoredEvents:  1,
		},
		{
			name:              "multiple non-empty X-Correlation-ID headers return 400",
			authToken:         "token",
			correlationHeader: []string{"corr-1", "corr-2"},
			body:              `{"intent":"push"}`,
			wantStatus:        http.StatusBadRequest,
			wantStoredEvents:  0,
		},
		{
			name:              "single non-empty X-Correlation-ID alongside blank header is accepted",
			authToken:         "token",
			correlationHeader: []string{"   ", "corr-only"},
			body:              `{"correlation_id":"body-ignored"}`,
			wantStatus:        http.StatusAccepted,
			wantCorrelationID: "corr-only",
			wantStoredEvents:  1,
		},
		{
			name:              "overlong X-Correlation-ID header returns 400",
			authToken:         "token",
			correlationHeader: []string{tooLong},
			body:              `{"intent":"push"}`,
			wantStatus:        http.StatusBadRequest,
			wantStoredEvents:  0,
		},
		{
			name:              "X-Correlation-ID with internal whitespace returns 400",
			authToken:         "token",
			correlationHeader: []string{"corr with space"},
			body:              `{"intent":"push"}`,
			wantStatus:        http.StatusBadRequest,
			wantStoredEvents:  0,
		},
		{
			name:              "X-Correlation-ID with control character returns 400",
			authToken:         "token",
			correlationHeader: []string{"corr\x00bad"},
			body:              `{"intent":"push"}`,
			wantStatus:        http.StatusBadRequest,
			wantStoredEvents:  0,
		},
		{
			name:              "X-Correlation-ID with disallowed comma returns 400",
			authToken:         "token",
			correlationHeader: []string{"corr-1,corr-2"},
			body:              `{"intent":"push"}`,
			wantStatus:        http.StatusBadRequest,
			wantStoredEvents:  0,
		},
		{
			name:              "unauthenticated request with invalid X-Correlation-ID returns 401",
			authToken:         "wrong-token",
			correlationHeader: []string{"invalid space!"},
			body:              `{"intent":"push"}`,
			wantStatus:        http.StatusUnauthorized,
			wantStoredEvents:  0,
		},
		{
			name:              "unauthenticated request with multiple X-Correlation-ID headers returns 401",
			authToken:         "",
			correlationHeader: []string{"corr-1", "corr-2"},
			body:              `{"intent":"push"}`,
			wantStatus:        http.StatusUnauthorized,
			wantStoredEvents:  0,
		},
		{
			name:              "absent header falls back to valid body correlation_id",
			authToken:         "token",
			body:              `{"correlation_id":"  body-snake-1  ","correlationId":"body-camel-1"}`,
			wantStatus:        http.StatusAccepted,
			wantCorrelationID: "body-snake-1",
			wantStoredEvents:  1,
		},
		{
			name:              "blank header falls back to valid body correlationId",
			authToken:         "token",
			correlationHeader: []string{"   "},
			body:              `{"correlationId":"body-camel-2"}`,
			wantStatus:        http.StatusAccepted,
			wantCorrelationID: "body-camel-2",
			wantStoredEvents:  1,
		},
		{
			name:              "invalid body correlation_id is silently ignored and falls back to event_id",
			authToken:         "token",
			body:              `{"correlation_id":"invalid space!"}`,
			wantStatus:        http.StatusAccepted,
			wantCorrelationID: generatedEventID,
			wantStoredEvents:  1,
		},
		{
			name:              "overlong body correlationId is silently ignored and falls back to event_id",
			authToken:         "token",
			body:              `{"correlationId":"` + tooLong + `"}`,
			wantStatus:        http.StatusAccepted,
			wantCorrelationID: generatedEventID,
			wantStoredEvents:  1,
		},
		{
			name:              "non-string body correlation_id and correlationId are silently ignored",
			authToken:         "token",
			body:              `{"correlation_id":12345,"correlationId":{"nested":true}}`,
			wantStatus:        http.StatusAccepted,
			wantCorrelationID: generatedEventID,
			wantStoredEvents:  1,
		},
		{
			name:              "null and array body correlation fields are silently ignored",
			authToken:         "token",
			body:              `{"correlation_id":null,"correlationId":["a","b"]}`,
			wantStatus:        http.StatusAccepted,
			wantCorrelationID: generatedEventID,
			wantStoredEvents:  1,
		},
		{
			name:              "invalid body correlation_id falls through to valid body correlationId",
			authToken:         "token",
			body:              `{"correlation_id":42,"correlationId":"camel-valid"}`,
			wantStatus:        http.StatusAccepted,
			wantCorrelationID: "camel-valid",
			wantStoredEvents:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newWebhookRouteStore()
			app := echo.New()
			RegisterRoutes(app, RouteOptions{
				Store:            store,
				WebhookBodyLimit: 1 << 20,
				NewEventID:       func() string { return generatedEventID },
			})

			req := httptest.NewRequest(http.MethodPost, "/api/webhooks/webhook.github.push", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			if tt.authToken != "" {
				req.Header.Set("Authorization", "Bearer "+tt.authToken)
			}
			for _, value := range tt.correlationHeader {
				req.Header.Add("X-Correlation-ID", value)
			}

			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if len(store.events) != tt.wantStoredEvents {
				t.Fatalf("stored events = %d, want %d", len(store.events), tt.wantStoredEvents)
			}
			if tt.wantStatus != http.StatusAccepted {
				return
			}

			var resp AcceptedResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode accepted response: %v", err)
			}
			if resp.CorrelationID != tt.wantCorrelationID {
				t.Fatalf("response correlation_id = %q, want %q", resp.CorrelationID, tt.wantCorrelationID)
			}
			stored, ok := store.events[generatedEventID]
			if !ok {
				t.Fatalf("expected stored event %q", generatedEventID)
			}
			if stored.CorrelationID != tt.wantCorrelationID {
				t.Fatalf("stored correlation_id = %q, want %q", stored.CorrelationID, tt.wantCorrelationID)
			}
		})
	}
}

func TestWebhookIdempotentReplayPreservesOriginalCorrelationID(t *testing.T) {
	store := newWebhookRouteStore()
	app := echo.New()
	nextID := 0
	RegisterRoutes(app, RouteOptions{
		Store:            store,
		WebhookBodyLimit: 1 << 20,
		NewEventID: func() string {
			nextID++
			if nextID == 1 {
				return "evt_first"
			}
			return "evt_second"
		},
	})

	first := httptest.NewRequest(http.MethodPost, "/api/webhooks/webhook.github.push", strings.NewReader(`{"intent":"push"}`))
	first.Header.Set("Authorization", "Bearer token")
	first.Header.Set("Content-Type", "application/json")
	first.Header.Set("Idempotency-Key", "idem-replay")
	first.Header.Set("X-Correlation-ID", "corr-original")
	firstRec := httptest.NewRecorder()
	app.ServeHTTP(firstRec, first)
	if firstRec.Code != http.StatusAccepted {
		t.Fatalf("first status = %d body = %s", firstRec.Code, firstRec.Body.String())
	}
	store.existingID = "evt_first"

	replay := httptest.NewRequest(http.MethodPost, "/api/webhooks/webhook.github.push", strings.NewReader(`{"intent":"push"}`))
	replay.Header.Set("Authorization", "Bearer token")
	replay.Header.Set("Content-Type", "application/json")
	replay.Header.Set("Idempotency-Key", "idem-replay")
	replay.Header.Set("X-Correlation-ID", "corr-replay-new")
	replayRec := httptest.NewRecorder()
	app.ServeHTTP(replayRec, replay)
	if replayRec.Code != http.StatusAccepted {
		t.Fatalf("replay status = %d body = %s", replayRec.Code, replayRec.Body.String())
	}

	var resp AcceptedResponse
	if err := json.Unmarshal(replayRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode replay response: %v", err)
	}
	if resp.EventID != "evt_first" || resp.CorrelationID != "corr-original" {
		t.Fatalf("replay response = %#v, want event_id=evt_first correlation_id=corr-original", resp)
	}
	if len(store.events) != 1 {
		t.Fatalf("stored events = %d, want 1", len(store.events))
	}
}

func TestEventHTTPDTOsExposePublisherProjectAndDispatchReasonNeverLastError(t *testing.T) {
	const secretLastError = "internal db error: /var/lib/ac/secret.db permission denied"
	now := time.Now().UTC().Truncate(time.Millisecond)

	store := newWebhookRouteStore()
	store.events["evt-dead"] = domain.TopicEventRecord{
		ID:                 "evt-dead",
		Sequence:           1,
		Topic:              "workflow.deploy.failed",
		Source:             domain.TopicEventSourceScheduler,
		CorrelationID:      "corr-dto",
		DispatchStatus:     domain.TopicEventDispatchDeadLetter,
		DispatchReason:     domain.EventDispatchReasonMaxHopDepthExceeded,
		PublisherType:      domain.TopicEventSourceScheduler,
		PublisherID:        "scheduler-1",
		PublisherRunID:     "run-1",
		PublisherProjectID: "proj-alpha",
		PayloadJSON:        `{"ok":true}`,
		LastError:          secretLastError,
		CreatedAt:          now,
	}
	store.events["evt-legacy-nosub"] = domain.TopicEventRecord{
		ID:                 "evt-legacy-nosub",
		Sequence:           2,
		Topic:              "workflow.deploy.unmatched",
		Source:             domain.TopicEventSourceScheduler,
		CorrelationID:      "corr-dto",
		DispatchStatus:     domain.TopicEventDispatchNoSubscriber,
		DispatchReason:     "", // legacy pre-v29 row; EffectiveDispatchReason derives no_subscriber
		PublisherType:      domain.TopicEventSourceScheduler,
		PublisherProjectID: "proj-beta",
		PayloadJSON:        `{}`,
		LastError:          secretLastError,
		CreatedAt:          now,
	}
	store.events["evt-unrecognized-reason"] = domain.TopicEventRecord{
		ID:                 "evt-unrecognized-reason",
		Sequence:           3,
		Topic:              "workflow.deploy.retry",
		Source:             domain.TopicEventSourceScheduler,
		CorrelationID:      "corr-dto",
		DispatchStatus:     domain.TopicEventDispatchRetrying,
		DispatchReason:     "raw error text must never leak",
		PublisherProjectID: "proj-gamma",
		PayloadJSON:        `{}`,
		LastError:          secretLastError,
		CreatedAt:          now,
	}

	app := echo.New()
	RegisterRoutes(app, RouteOptions{Store: store, QueryStore: store})

	// 1. GET /api/events/:event_id (TopicEventJSON)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/events/evt-dead", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/events/evt-dead status = %d body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "last_error") || strings.Contains(rec.Body.String(), secretLastError) {
		t.Fatalf("TopicEventJSON leaked last_error: %s", rec.Body.String())
	}
	var single TopicEventResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &single); err != nil {
		t.Fatalf("decode TopicEventResponse: %v", err)
	}
	if single.Event.PublisherProjectID != "proj-alpha" || single.Event.DispatchReason != domain.EventDispatchReasonMaxHopDepthExceeded {
		t.Fatalf("TopicEventJSON = %#v, want publisher_project_id=proj-alpha dispatch_reason=%q",
			single.Event, domain.EventDispatchReasonMaxHopDepthExceeded)
	}

	// Unrecognized dispatch_reason must be stripped via EffectiveDispatchReason.
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/events/evt-unrecognized-reason", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/events/evt-unrecognized-reason status = %d body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "raw error text") || strings.Contains(rec.Body.String(), "last_error") {
		t.Fatalf("TopicEventJSON leaked raw reason or last_error: %s", rec.Body.String())
	}
	var stripped TopicEventResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &stripped); err != nil {
		t.Fatalf("decode stripped response: %v", err)
	}
	if stripped.Event.DispatchReason != "" {
		t.Fatalf("unrecognized dispatch_reason = %q, want empty", stripped.Event.DispatchReason)
	}

	// 2. GET /api/events?view=summary (EventSummaryJSON)
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/events?correlation_id=corr-dto&view=summary", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET summary status = %d body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "last_error") || strings.Contains(rec.Body.String(), secretLastError) || strings.Contains(rec.Body.String(), "raw error text") {
		t.Fatalf("EventSummaryListResponse leaked internal error: %s", rec.Body.String())
	}
	var summaryList EventSummaryListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &summaryList); err != nil {
		t.Fatalf("decode EventSummaryListResponse: %v", err)
	}
	byID := map[string]EventSummaryJSON{}
	for _, item := range summaryList.Items {
		byID[item.EventID] = item
	}
	if got := byID["evt-dead"]; got.PublisherProjectID != "proj-alpha" || got.DispatchReason != domain.EventDispatchReasonMaxHopDepthExceeded {
		t.Fatalf("summary evt-dead = %#v", got)
	}
	if got := byID["evt-legacy-nosub"]; got.PublisherProjectID != "proj-beta" || got.DispatchReason != domain.EventDispatchReasonNoSubscriber {
		t.Fatalf("summary evt-legacy-nosub = %#v, want derived no_subscriber", got)
	}
	if got := byID["evt-unrecognized-reason"]; got.PublisherProjectID != "proj-gamma" || got.DispatchReason != "" {
		t.Fatalf("summary evt-unrecognized-reason = %#v, want empty dispatch_reason", got)
	}

	// 3. GET /api/events/:event_id/trace (EventTraceResponse.Event -> EventSummaryJSON)
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/events/evt-legacy-nosub/trace", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET trace status = %d body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "last_error") || strings.Contains(rec.Body.String(), secretLastError) {
		t.Fatalf("EventTraceResponse leaked last_error: %s", rec.Body.String())
	}
	var trace EventTraceResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &trace); err != nil {
		t.Fatalf("decode EventTraceResponse: %v", err)
	}
	if trace.Event.PublisherProjectID != "proj-beta" || trace.Event.DispatchReason != domain.EventDispatchReasonNoSubscriber {
		t.Fatalf("trace.Event = %#v, want publisher_project_id=proj-beta dispatch_reason=no_subscriber", trace.Event)
	}
}

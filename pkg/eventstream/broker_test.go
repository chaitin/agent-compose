package eventstream

import (
	"errors"
	"testing"
	"time"
)

func testConfig() Config {
	return Config{
		Enabled:          true,
		MaxSubscribers:   4,
		SubscriberBuffer: 4,
		ReplayEvents:     4,
		IdleTimeout:      time.Hour,
		Heartbeat:        time.Second,
		MaxBatchEvents:   8,
	}
}

func testEvent(eventType, projectID string, severity Severity) *Event {
	return &Event{Type: eventType, ProjectID: projectID, Severity: severity}
}

func mustFilter(t *testing.T, projectIDs, eventTypes []string, min Severity, includeLogs bool) Filter {
	t.Helper()
	filter, err := NewFilter(projectIDs, eventTypes, min, includeLogs)
	if err != nil {
		t.Fatalf("NewFilter: %v", err)
	}
	return filter
}

func receive(t *testing.T, ch <-chan *Event) *Event {
	t.Helper()
	select {
	case event, ok := <-ch:
		if !ok {
			t.Fatal("subscription channel closed")
		}
		return event
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for event")
		return nil
	}
}

func expectNoEvent(t *testing.T, ch <-chan *Event) {
	t.Helper()
	select {
	case event := <-ch:
		t.Fatalf("unexpected event %q", event.Type)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestBrokerRequiresEnabled(t *testing.T) {
	broker := NewBroker(Config{})
	if broker.Enabled() {
		t.Fatal("zero config enabled the broker")
	}
	if _, _, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), ""); !errors.Is(err, ErrDisabled) {
		t.Fatalf("Subscribe error = %v, want ErrDisabled", err)
	}
	if broker.Publish(testEvent(TypeRunStatus, "p1", SeverityInfo)) {
		t.Fatal("disabled broker published an event")
	}
}

func TestBrokerFiltersProjectTypeAndSeverity(t *testing.T) {
	broker := NewBroker(testConfig())
	defer broker.Close()
	filter := mustFilter(t, []string{"p1"}, []string{TypeRunStatus}, SeverityWarning, false)
	sub, resume, err := broker.Subscribe(filter, "")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()
	if resume.SyncRequired {
		t.Fatal("fresh subscription unexpectedly required sync")
	}
	if !broker.Active() || broker.SubscriberCount() != 1 {
		t.Fatalf("active=%v subscribers=%d", broker.Active(), broker.SubscriberCount())
	}

	broker.Publish(testEvent(TypeRunStatus, "p1", SeverityInfo))
	if !broker.Publish(testEvent(TypeRunStatus, "p1", SeverityWarning)) {
		t.Fatal("matching event was not delivered")
	}
	broker.Publish(testEvent(TypeRunStatus, "p2", SeverityError))
	broker.Publish(testEvent(TypeSchedulerEvent, "p1", SeverityError))
	event := receive(t, sub.Events())
	if event.Type != TypeRunStatus || event.ProjectID != "p1" || event.Severity != SeverityWarning {
		t.Fatalf("event = %+v", event)
	}
	if event.ID == "" || event.Cursor == "" || event.Sequence == 0 {
		t.Fatalf("event identity missing: %+v", event)
	}
	expectNoEvent(t, sub.Events())
}

func TestBrokerLogFiltering(t *testing.T) {
	explicit, err := NewFilter(nil, []string{TypeRunLog}, SeverityInfo, false)
	if err != nil {
		t.Fatalf("explicit log type rejected: %v", err)
	}
	if !explicit.Matches(testEvent(TypeRunLog, "p1", SeverityInfo)) || explicit.Matches(testEvent(TypeSandboxCellOutput, "p1", SeverityInfo)) {
		t.Fatal("explicit log type must include only that log type")
	}
	broker := NewBroker(testConfig())
	defer broker.Close()
	sub, _, err := broker.Subscribe(mustFilter(t, nil, []string{"run.*"}, SeverityInfo, false), "")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()
	if broker.Publish(testEvent(TypeRunLog, "p1", SeverityInfo)) {
		t.Fatal("log event delivered by a wildcard without include_logs")
	}
	if !broker.Publish(testEvent(TypeRunStatus, "p1", SeverityInfo)) {
		t.Fatal("run status event was not delivered")
	}
	if event := receive(t, sub.Events()); event.Type != TypeRunStatus {
		t.Fatalf("event type = %q", event.Type)
	}

	exactSub, _, err := broker.Subscribe(explicit, "")
	if err != nil {
		t.Fatalf("Subscribe explicit log: %v", err)
	}
	defer exactSub.Close()
	if !broker.Publish(testEvent(TypeRunLog, "p1", SeverityInfo)) {
		t.Fatal("explicit log type was not delivered")
	}
	if event := receive(t, exactSub.Events()); event.Type != TypeRunLog {
		t.Fatalf("explicit event type = %q", event.Type)
	}
}

func TestBrokerReplaysFromRingAndRejectsExpiredCursors(t *testing.T) {
	cfg := testConfig()
	cfg.ReplayEvents = 3
	broker := NewBroker(cfg)
	defer broker.Close()
	first, _, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), "")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	for i := 0; i < 4; i++ {
		broker.Publish(testEvent(TypeRunStatus, "p1", SeverityInfo))
	}
	cursor := EncodeCursorMust(t, broker, 2)
	first.Close()

	replayed, resume, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), cursor)
	if err != nil {
		t.Fatalf("Subscribe replay: %v", err)
	}
	defer replayed.Close()
	if resume.SyncRequired {
		t.Fatalf("replay unexpectedly required sync: %s", resume.Reason)
	}
	if len(resume.Replay) != 2 {
		t.Fatalf("replay length = %d, want 2", len(resume.Replay))
	}
	if resume.Replay[0].Sequence != 3 || resume.Replay[1].Sequence != 4 {
		t.Fatalf("replay sequences = %d, %d", resume.Replay[0].Sequence, resume.Replay[1].Sequence)
	}
	replayed.Close()

	expired, resume, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), EncodeCursorMust(t, broker, 0))
	if err != nil {
		t.Fatalf("Subscribe expired: %v", err)
	}
	defer expired.Close()
	if !resume.SyncRequired || resume.Reason != "cursor_expired" {
		t.Fatalf("expired resume = %+v", resume)
	}
}

func TestBrokerEpochChangeRequiresSync(t *testing.T) {
	broker := NewBroker(testConfig())
	now := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	broker.now = func() time.Time { return now }
	epochs := []string{"epoch-1", "epoch-2"}
	broker.newEpoch = func() string {
		epoch := epochs[0]
		epochs = epochs[1:]
		return epoch
	}
	sub, _, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), "")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	broker.Publish(testEvent(TypeRunStatus, "p1", SeverityInfo))
	cursor := EncodeCursorMust(t, broker, 1)
	sub.Close()
	broker.deactivateIfIdleAt(now.Add(2 * time.Hour))

	restarted, resume, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), cursor)
	if err != nil {
		t.Fatalf("Subscribe after idle: %v", err)
	}
	defer restarted.Close()
	if !resume.SyncRequired || resume.Reason != "epoch_changed" {
		t.Fatalf("resume = %+v", resume)
	}
}

func TestBrokerSlowSubscriberDropsAndReportsGap(t *testing.T) {
	cfg := testConfig()
	cfg.SubscriberBuffer = 1
	broker := NewBroker(cfg)
	defer broker.Close()
	sub, _, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), "")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()
	if !broker.Publish(testEvent(TypeRunStatus, "p1", SeverityInfo)) {
		t.Fatal("first event was not delivered")
	}
	broker.Publish(testEvent(TypeRunStatus, "p1", SeverityInfo))
	count, first, last := sub.TakeDropped()
	if count != 1 || first == "" || last == "" || first != last {
		t.Fatalf("dropped count=%d first=%q last=%q", count, first, last)
	}
	if event := receive(t, sub.Events()); event.Sequence != 1 {
		t.Fatalf("first delivered sequence = %d", event.Sequence)
	}
}

func TestBrokerMaxSubscribers(t *testing.T) {
	cfg := testConfig()
	cfg.MaxSubscribers = 1
	broker := NewBroker(cfg)
	defer broker.Close()
	sub, _, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), "")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()
	if _, _, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), ""); !errors.Is(err, ErrTooManySubscribers) {
		t.Fatalf("second Subscribe error = %v, want ErrTooManySubscribers", err)
	}
}

func TestBrokerCloseUnsubscribesAndRejectsNewWork(t *testing.T) {
	broker := NewBroker(testConfig())
	sub, _, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), "")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	broker.Close()
	if _, ok := <-sub.Events(); ok {
		t.Fatal("subscription channel remained open after broker close")
	}
	if _, _, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), ""); !errors.Is(err, ErrClosed) {
		t.Fatalf("Subscribe after close error = %v, want ErrClosed", err)
	}
	if broker.Publish(testEvent(TypeRunStatus, "p1", SeverityInfo)) {
		t.Fatal("closed broker published")
	}
}

func TestCursorRoundTripAndRejectsMalformed(t *testing.T) {
	token := EncodeCursor("epoch-1", 42)
	cursor, err := DecodeCursor(token)
	if err != nil || cursor.Epoch != "epoch-1" || cursor.Sequence != 42 {
		t.Fatalf("DecodeCursor(%q) = %+v, %v", token, cursor, err)
	}
	for _, raw := range []string{"", "not-base64!", EncodeCursor("", 1)} {
		if _, err := DecodeCursor(raw); !errors.Is(err, ErrInvalidCursor) {
			t.Fatalf("DecodeCursor(%q) error = %v", raw, err)
		}
	}
}

// EncodeCursorMust returns the cursor of an event with the given sequence. It
// is a test helper for replay tests that do not retain the original event.
func EncodeCursorMust(t *testing.T, broker *Broker, sequence uint64) string {
	t.Helper()
	epoch, _, _ := broker.Head()
	if epoch == "" {
		t.Fatal("broker is not active")
	}
	return EncodeCursor(epoch, sequence)
}

func TestEventCatalogAndSeverityParsing(t *testing.T) {
	types := EventTypes()
	if len(types) == 0 || types[0] != TypeRunStatus {
		t.Fatalf("EventTypes = %#v", types)
	}
	types[0] = "mutated"
	if EventTypes()[0] != TypeRunStatus {
		t.Fatal("EventTypes returned its backing slice")
	}
	if !IsKnownType(TypeRunEvent) || !IsKnownType(TypeExecutionEventChanged) || IsKnownType("run.unknown") {
		t.Fatal("IsKnownType mismatch")
	}
	if IsLogType(TypeExecutionEventChanged) {
		t.Fatal("execution.event.changed must not be classified as a log type")
	}
	for level, want := range map[string]Severity{"": SeverityInfo, "info": SeverityInfo, "warn": SeverityWarning, "warning": SeverityWarning, "error": SeverityError, "fatal": SeverityError} {
		if got := ParseSeverity(level); got != want {
			t.Fatalf("ParseSeverity(%q) = %v, want %v", level, got, want)
		}
	}
	filter := mustFilter(t, nil, []string{"run.*"}, SeverityInfo, true)
	if !filter.IncludeLogs() {
		t.Fatal("IncludeLogs false for includeLogs filter")
	}
}

func TestBrokerExecutionEventChangedFilterAndReplay(t *testing.T) {
	cfg := testConfig()
	cfg.ReplayEvents = 4
	broker := NewBroker(cfg)
	defer broker.Close()

	exactSub, _, err := broker.Subscribe(mustFilter(t, []string{"p1"}, []string{TypeExecutionEventChanged}, SeverityInfo, false), "")
	if err != nil {
		t.Fatalf("Subscribe exact: %v", err)
	}
	defer exactSub.Close()
	wildcardSub, _, err := broker.Subscribe(mustFilter(t, nil, []string{"execution.*"}, SeverityInfo, false), "")
	if err != nil {
		t.Fatalf("Subscribe wildcard: %v", err)
	}
	defer wildcardSub.Close()

	if !broker.Publish(&Event{
		Type:                  TypeExecutionEventChanged,
		ProjectID:             "p1",
		Severity:              SeverityWarning,
		ExecutionEventChanged: &ExecutionEventChangedEvent{EventID: "evt_1"},
	}) {
		t.Fatal("execution.event.changed was not delivered")
	}
	gotExact := receive(t, exactSub.Events())
	gotWild := receive(t, wildcardSub.Events())
	if gotExact.ID == "" || gotExact.ID != gotWild.ID || gotExact.ExecutionEventChanged.EventID != "evt_1" {
		t.Fatalf("delivered = %+v / %+v", gotExact, gotWild)
	}

	// Non-log event enters replay ring and is replayed on reconnect.
	replaySub, resume, err := broker.Subscribe(mustFilter(t, []string{"p1"}, []string{TypeExecutionEventChanged}, SeverityInfo, false), EncodeCursorMust(t, broker, 0))
	if err != nil {
		t.Fatalf("Subscribe replay: %v", err)
	}
	defer replaySub.Close()
	if resume.SyncRequired || len(resume.Replay) != 1 || resume.Replay[0].ID != gotExact.ID {
		t.Fatalf("replay = %+v, want event %q", resume, gotExact.ID)
	}
}

func TestBrokerNeedsEventsFor(t *testing.T) {
	var nilBroker *Broker
	if nilBroker.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("nil broker reported subscribers")
	}

	disabled := NewBroker(Config{Enabled: false})
	if disabled.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("disabled broker reported subscribers")
	}

	cfg := testConfig()
	cfg.ReplayEvents = 0
	broker := NewBroker(cfg)
	defer broker.Close()
	if broker.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("inactive broker reported subscribers")
	}

	// Log-only subscriber does not match execution.event.changed.
	logSub, _, err := broker.Subscribe(mustFilter(t, nil, []string{TypeRunLog}, SeverityInfo, false), "")
	if err != nil {
		t.Fatalf("Subscribe log: %v", err)
	}
	if !broker.NeedsEventsFor(TypeRunLog) {
		t.Fatal("expected run.log subscriber match")
	}
	if broker.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("run.log-only subscriber unexpectedly matched execution.event.changed")
	}
	if broker.NeedsEventsFor("") {
		t.Fatal("empty event type unexpectedly matched")
	}

	// Unrelated wildcard does not match execution.event.changed or run.log (when includeLogs=false).
	runWildSub, _, err := broker.Subscribe(mustFilter(t, nil, []string{"run.*"}, SeverityInfo, false), "")
	if err != nil {
		t.Fatalf("Subscribe run.*: %v", err)
	}
	if !broker.NeedsEventsFor(TypeRunStatus) {
		t.Fatal("run.* subscriber should match run.status")
	}
	if broker.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("run.* subscriber unexpectedly matched execution.event.changed")
	}
	logSub.Close()
	if broker.NeedsEventsFor(TypeRunLog) {
		t.Fatal("run.* without includeLogs unexpectedly matched run.log")
	}

	// Exact TypeExecutionEventChanged subscriber matches.
	exactSub, _, err := broker.Subscribe(mustFilter(t, []string{"p1"}, []string{TypeExecutionEventChanged}, SeverityError, false), "")
	if err != nil {
		t.Fatalf("Subscribe exact: %v", err)
	}
	if !broker.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("exact execution.event.changed subscriber did not match")
	}
	exactSub.Close()
	if broker.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("closed exact subscriber still matched")
	}

	// Wildcard execution.* subscriber matches.
	wildSub, _, err := broker.Subscribe(mustFilter(t, nil, []string{"execution.*"}, SeverityInfo, false), "")
	if err != nil {
		t.Fatalf("Subscribe execution.*: %v", err)
	}
	if !broker.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("execution.* subscriber did not match execution.event.changed")
	}
	wildSub.Close()
	if broker.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("closed execution.* subscriber still matched")
	}

	// Unfiltered (empty type list) subscriber matches all non-log types including execution.event.changed.
	allSub, _, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), "")
	if err != nil {
		t.Fatalf("Subscribe all: %v", err)
	}
	if !broker.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("unfiltered subscriber did not match execution.event.changed")
	}
	if broker.NeedsEventsFor(TypeRunLog) {
		t.Fatal("unfiltered subscriber with includeLogs=false unexpectedly matched run.log")
	}

	// With replay disabled, only live subscriptions require events.
	allSub.Close()
	runWildSub.Close()
	if !broker.Active() {
		t.Fatal("expected broker to remain active during idle window")
	}
	if broker.NeedsEventsFor(TypeExecutionEventChanged) || broker.NeedsEventsFor(TypeRunStatus) {
		t.Fatal("broker with zero live subscribers reported matches")
	}

	broker.Close()
	if broker.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("closed broker reported subscribers")
	}
}

func TestBrokerDisabledReplayRequiresSyncEvenAtHead(t *testing.T) {
	cfg := testConfig()
	cfg.ReplayEvents = 0
	broker := NewBroker(cfg)
	defer broker.Close()
	filter := mustFilter(t, nil, []string{TypeExecutionEventChanged}, SeverityInfo, false)
	sub, initial, err := broker.Subscribe(filter, "")
	if err != nil || initial.SyncRequired {
		t.Fatalf("initial subscription: %+v, %v", initial, err)
	}
	sub.Close()
	// No producer was active during the disconnect, so the head did not move.
	resumed, result, err := broker.Subscribe(filter, initial.HeadCursor)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if !result.SyncRequired || result.Reason != "replay_disabled" || len(result.Replay) != 0 {
		t.Fatalf("resume without replay: %+v", result)
	}
}

func TestBrokerReplayInterestEndsWithEpoch(t *testing.T) {
	b := NewBroker(testConfig())
	defer b.Close()
	sub, _, err := b.Subscribe(mustFilter(t, nil, []string{"execution.*"}, SeverityInfo, false), "")
	if err != nil {
		t.Fatal(err)
	}
	sub.Close()
	if !b.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("lost replay interest during idle period")
	}
	if !b.deactivateIfIdleAt(b.now().Add(b.cfg.IdleTimeout)) {
		t.Fatal("expected idle expiry")
	}
	logs, _, err := b.Subscribe(mustFilter(t, nil, []string{TypeRunLog}, SeverityInfo, false), "")
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	if b.NeedsEventsFor(TypeExecutionEventChanged) {
		t.Fatal("replay interest leaked across epochs")
	}
}

func TestBrokerWidenedFilterCursorResumeRequiresSync(t *testing.T) {
	t.Run("untracked type added on reconnect", func(t *testing.T) {
		broker := NewBroker(testConfig())
		defer broker.Close()

		sub, initial, err := broker.Subscribe(mustFilter(t, nil, []string{TypeRunStatus}, SeverityInfo, false), "")
		if err != nil {
			t.Fatalf("Subscribe initial: %v", err)
		}
		sub.Close()

		widened, resume, err := broker.Subscribe(
			mustFilter(t, nil, []string{TypeRunStatus, TypeExecutionEventChanged}, SeverityInfo, false),
			initial.HeadCursor,
		)
		if err != nil {
			t.Fatalf("Subscribe widened: %v", err)
		}
		defer widened.Close()
		if !resume.SyncRequired || resume.Reason != "replay_incomplete" || len(resume.Replay) != 0 {
			t.Fatalf("widened resume = %+v, want SyncRequired reason=replay_incomplete", resume)
		}
	})

	t.Run("log-only subscriber widens to unfiltered", func(t *testing.T) {
		broker := NewBroker(testConfig())
		defer broker.Close()

		sub, initial, err := broker.Subscribe(mustFilter(t, nil, []string{TypeRunLog}, SeverityInfo, false), "")
		if err != nil {
			t.Fatalf("Subscribe log: %v", err)
		}
		sub.Close()

		widened, resume, err := broker.Subscribe(mustFilter(t, nil, nil, SeverityInfo, false), initial.HeadCursor)
		if err != nil {
			t.Fatalf("Subscribe unfiltered: %v", err)
		}
		defer widened.Close()
		if !resume.SyncRequired || resume.Reason != "replay_incomplete" || len(resume.Replay) != 0 {
			t.Fatalf("unfiltered resume = %+v, want SyncRequired reason=replay_incomplete", resume)
		}
	})

	t.Run("type tracked later in epoch than cursor sequence", func(t *testing.T) {
		broker := NewBroker(testConfig())
		defer broker.Close()

		sub1, initial1, err := broker.Subscribe(mustFilter(t, nil, []string{TypeRunStatus}, SeverityInfo, false), "")
		if err != nil {
			t.Fatalf("Subscribe client 1: %v", err)
		}
		if !broker.Publish(testEvent(TypeRunStatus, "p1", SeverityInfo)) {
			t.Fatal("run.status event was not delivered")
		}
		ev1 := receive(t, sub1.Events())
		sub1.Close()

		// A topic event skipped while execution.event.changed is untracked does
		// not advance b.seq, so client 2 subscribing mid-epoch must establish a
		// watermark barrier above ev1.Cursor.
		sub2, initial2, err := broker.Subscribe(mustFilter(t, nil, []string{TypeExecutionEventChanged}, SeverityInfo, false), "")
		if err != nil {
			t.Fatalf("Subscribe client 2: %v", err)
		}
		if !broker.Publish(testEvent(TypeExecutionEventChanged, "p1", SeverityInfo)) {
			t.Fatal("execution.event.changed event was not delivered")
		}
		sub2.Close()

		// Client 1's cursors (both initial seq=0 and ev1 seq=1) predate
		// execution.event.changed tracking and must require sync when widening.
		for name, cursor := range map[string]string{
			"initial cursor": initial1.HeadCursor,
			"last event":     ev1.Cursor,
		} {
			resumed1, resume1, err := broker.Subscribe(
				mustFilter(t, nil, []string{TypeRunStatus, TypeExecutionEventChanged}, SeverityInfo, false),
				cursor,
			)
			if err != nil {
				t.Fatalf("Subscribe client 1 widened (%s): %v", name, err)
			}
			resumed1.Close()
			if !resume1.SyncRequired || resume1.Reason != "replay_incomplete" || len(resume1.Replay) != 0 {
				t.Fatalf("client 1 widened (%s) resume = %+v, want SyncRequired reason=replay_incomplete", name, resume1)
			}
		}

		// Client 1 keeping its narrow run.status filter replays normally without sync.
		narrow1, narrowResume1, err := broker.Subscribe(
			mustFilter(t, nil, []string{TypeRunStatus}, SeverityInfo, false),
			ev1.Cursor,
		)
		if err != nil {
			t.Fatalf("Subscribe client 1 narrow: %v", err)
		}
		narrow1.Close()
		if narrowResume1.SyncRequired || len(narrowResume1.Replay) != 0 {
			t.Fatalf("client 1 narrow resume = %+v, want SyncRequired=false", narrowResume1)
		}

		// Client 2's cursor matches execution.event.changed tracking and replays normally.
		resumed2, resume2, err := broker.Subscribe(
			mustFilter(t, nil, []string{TypeExecutionEventChanged}, SeverityInfo, false),
			initial2.HeadCursor,
		)
		if err != nil {
			t.Fatalf("Subscribe client 2 replay: %v", err)
		}
		defer resumed2.Close()
		if resume2.SyncRequired || len(resume2.Replay) != 1 || resume2.Replay[0].Type != TypeExecutionEventChanged {
			t.Fatalf("client 2 replay = %+v, want 1 replayed execution.event.changed", resume2)
		}
	})

	t.Run("mid-epoch tracking on empty ring still guards seq 0 widening", func(t *testing.T) {
		broker := NewBroker(testConfig())
		defer broker.Close()

		sub1, initial1, err := broker.Subscribe(mustFilter(t, nil, []string{TypeRunStatus}, SeverityInfo, false), "")
		if err != nil {
			t.Fatalf("Subscribe client 1: %v", err)
		}
		sub1.Close()

		sub2, initial2, err := broker.Subscribe(mustFilter(t, nil, []string{TypeExecutionEventChanged}, SeverityInfo, false), "")
		if err != nil {
			t.Fatalf("Subscribe client 2: %v", err)
		}
		sub2.Close()

		// Client 1 widening from seq=0 must require sync because events could
		// have been skipped before client 2 activated execution.event.changed.
		widened, widenedResume, err := broker.Subscribe(
			mustFilter(t, nil, []string{TypeRunStatus, TypeExecutionEventChanged}, SeverityInfo, false),
			initial1.HeadCursor,
		)
		if err != nil {
			t.Fatalf("Subscribe widened: %v", err)
		}
		widened.Close()
		if !widenedResume.SyncRequired || widenedResume.Reason != "replay_incomplete" {
			t.Fatalf("widened resume = %+v, want SyncRequired reason=replay_incomplete", widenedResume)
		}

		// Client 1 keeping run.status and client 2 keeping execution.event.changed
		// both resume cleanly without spurious SyncRequired.
		narrow1, narrowResume1, err := broker.Subscribe(
			mustFilter(t, nil, []string{TypeRunStatus}, SeverityInfo, false),
			initial1.HeadCursor,
		)
		if err != nil {
			t.Fatalf("Subscribe narrow1: %v", err)
		}
		narrow1.Close()
		if narrowResume1.SyncRequired {
			t.Fatalf("narrow1 resume = %+v, want SyncRequired=false", narrowResume1)
		}
		same2, sameResume2, err := broker.Subscribe(
			mustFilter(t, nil, []string{TypeExecutionEventChanged}, SeverityInfo, false),
			initial2.HeadCursor,
		)
		if err != nil {
			t.Fatalf("Subscribe same2: %v", err)
		}
		same2.Close()
		if sameResume2.SyncRequired {
			t.Fatalf("same2 resume = %+v, want SyncRequired=false", sameResume2)
		}
	})

	t.Run("same or narrower filter replays normally", func(t *testing.T) {
		broker := NewBroker(testConfig())
		defer broker.Close()

		sub, initial, err := broker.Subscribe(
			mustFilter(t, nil, []string{TypeRunStatus, TypeExecutionEventChanged}, SeverityInfo, false),
			"",
		)
		if err != nil {
			t.Fatalf("Subscribe initial: %v", err)
		}
		broker.Publish(testEvent(TypeRunStatus, "p1", SeverityInfo))
		broker.Publish(testEvent(TypeExecutionEventChanged, "p1", SeverityInfo))
		sub.Close()

		sameSub, sameResume, err := broker.Subscribe(
			mustFilter(t, nil, []string{TypeRunStatus, TypeExecutionEventChanged}, SeverityInfo, false),
			initial.HeadCursor,
		)
		if err != nil {
			t.Fatalf("Subscribe same filter: %v", err)
		}
		defer sameSub.Close()
		if sameResume.SyncRequired || len(sameResume.Replay) != 2 {
			t.Fatalf("same filter resume = %+v, want 2 replayed events", sameResume)
		}

		narrowSub, narrowResume, err := broker.Subscribe(
			mustFilter(t, nil, []string{TypeRunStatus}, SeverityInfo, false),
			initial.HeadCursor,
		)
		if err != nil {
			t.Fatalf("Subscribe narrower filter: %v", err)
		}
		defer narrowSub.Close()
		if narrowResume.SyncRequired || len(narrowResume.Replay) != 1 || narrowResume.Replay[0].Type != TypeRunStatus {
			t.Fatalf("narrower filter resume = %+v, want 1 run.status replay", narrowResume)
		}
	})
}

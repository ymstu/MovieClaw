package httpapi

import (
	"testing"
	"time"
)

func TestPlaybackActivityRegistrySemantics(t *testing.T) {
	clientA := playbackClientInfo{Name: "MovieClaw Web", DeviceName: "Chrome", DeviceID: "dev1"}
	clientB := playbackClientInfo{Name: "MovieClaw iOS", DeviceName: "iPhone", DeviceID: "dev2"}
	unitA := playbackUnitKey{ItemID: 1, Season: 0, Episode: 0}
	unitB := playbackUnitKey{ItemID: 2, Season: 1, Episode: 1}

	a := newPlaybackActivity()
	// reportStart creates a session and repeated start on the same unit preserves identity.
	a.reportStart("dev1", 1, clientA, unitA)
	if !a.hasSession("dev1") {
		t.Fatal("reportStart should create session")
	}
	first := a.current("dev1")
	if first == nil || first.Unit != unitA || first.MemberID != 1 || first.Client != clientA {
		t.Fatalf("current=%+v", first)
	}
	started := first.StartedAt
	time.Sleep(2 * time.Millisecond)
	a.reportStart("dev1", 7, clientB, unitA)
	same := a.current("dev1")
	if same == nil || same.StartedAt != started || same.MemberID != 7 || same.Client != clientB {
		t.Fatalf("repeated start should keep identity: %+v", same)
	}
	pos := int64(1234)
	paused := true
	a.reportProgress("dev1", 7, clientB, unitA, &pos, &paused)
	prog := a.current("dev1")
	if prog.PositionMs == nil || *prog.PositionMs != 1234 || !prog.Paused || prog.StartedAt != started {
		t.Fatalf("progress=%+v", prog)
	}
	// Progress without position/paused keeps the previous values.
	a.reportProgress("dev1", 7, clientB, unitA, nil, nil)
	if prog.PositionMs == nil || *prog.PositionMs != 1234 || !prog.Paused {
		t.Fatalf("progress should keep prior fields: %+v", prog)
	}
	// Switching unit in progress replaces the session and updates position.
	nextPos := int64(10)
	nextPaused := false
	a.reportProgress("dev1", 7, clientB, unitB, &nextPos, &nextPaused)
	if cur := a.current("dev1"); cur == nil || cur.Unit != unitB || cur.Paused || *cur.PositionMs != 10 {
		t.Fatalf("switched unit session=%+v", cur)
	}
	// Progress without a session rebuilds one in place.
	a.reportProgress("dev-missing", 3, clientA, unitA, &pos, nil)
	if cur := a.current("dev-missing"); cur == nil || cur.MemberID != 3 || *cur.PositionMs != 1234 {
		t.Fatalf("rebuilt session=%+v", cur)
	}

	// Admin end removes the live session and blocks progress/restore during grace.
	a.endDevice("dev1")
	if a.hasSession("dev1") || a.current("dev1") != nil {
		t.Fatal("endDevice should remove session")
	}
	a.reportProgress("dev1", 7, clientB, unitB, &nextPos, nil)
	if a.hasSession("dev1") {
		t.Fatal("progress during end grace must be ignored")
	}
	restorePos := int64(55)
	restoreStart := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	a.restoreSession("dev1", 7, clientB, unitB, &restorePos, &restoreStart)
	if a.hasSession("dev1") {
		t.Fatal("restore during end grace must be ignored")
	}
	// reportStart clears the grace window and starts a fresh session.
	a.reportStart("dev1", 7, clientB, unitB)
	if cur := a.current("dev1"); cur == nil || cur.Unit != unitB {
		t.Fatalf("start after grace=%+v", cur)
	}
	// Expired grace window allows progress to rebuild.
	a.endedUntil["dev-expired"] = time.Now().Add(-time.Second)
	a.reportProgress("dev-expired", 4, clientA, unitA, &pos, nil)
	if !a.hasSession("dev-expired") {
		t.Fatal("expired end grace should allow progress")
	}
	if _, still := a.endedUntil["dev-expired"]; still {
		t.Fatal("expired ended entry should be pruned")
	}

	// restoreSession fills missing session metadata, but never overwrites an existing one.
	a.reportStop("dev2")
	a.restoreSession("dev2", 2, clientB, unitB, &restorePos, &restoreStart)
	restored := a.current("dev2")
	if restored == nil || restored.MemberID != 2 || restored.Unit != unitB || !restored.LocalStreamed ||
		restored.PositionMs == nil || *restored.PositionMs != 55 || !restored.StartedAt.Equal(restoreStart) {
		t.Fatalf("restored session=%+v", restored)
	}
	a.restoreSession("dev2", 99, clientA, unitA, nil, nil)
	if cur := a.current("dev2"); cur.MemberID != 2 || cur.Unit != unitB {
		t.Fatalf("restore must not overwrite existing session: %+v", cur)
	}
	// restoreSession without started_at uses the current time.
	a.restoreSession("dev3", 2, clientB, unitA, nil, nil)
	if cur := a.current("dev3"); cur == nil || cur.StartedAt.IsZero() || !cur.LocalStreamed {
		t.Fatalf("restore without start=%+v", cur)
	}
	a.reportStop("dev3")

	// TTL: current hides expired sessions while hasSession still sees them; snapshot prunes.
	a.reportProgress("dev-stale", 5, clientA, unitA, &pos, nil)
	if s := a.sessions["dev-stale"]; s != nil {
		s.LastActivity = time.Now().Add(-activitySessionTTL - time.Second)
	}
	if a.current("dev-stale") != nil {
		t.Fatal("current should hide expired session")
	}
	if !a.hasSession("dev-stale") {
		t.Fatal("hasSession checks registry presence like Python")
	}
	sessions, _ := a.snapshot()
	for _, s := range sessions {
		if s.DeviceID == "dev-stale" {
			t.Fatalf("snapshot kept expired session: %+v", s)
		}
	}
	if a.hasSession("dev-stale") {
		t.Fatal("snapshot should prune expired session")
	}

	// Stream registration marks matching sessions local; snapshot backfills when session came later.
	fileID := int64(42)
	meter := a.registerStream("dev-stream", streamKindPlay, 6, unitA, &fileID, "movie.mkv", 1000, clientA, 100, nil)
	a.reportStart("dev-stream", 6, clientA, unitA)
	if a.sessions["dev-stream"].LocalStreamed {
		t.Fatal("session created after stream registration starts unmarked")
	}
	sessions, meters := a.snapshot()
	if len(meters) != 1 || meters[0] != meter {
		t.Fatalf("snapshot meters=%v", meters)
	}
	for _, s := range sessions {
		if s.DeviceID == "dev-stream" && !s.LocalStreamed {
			t.Fatal("snapshot should backfill LocalStreamed for matching stream")
		}
	}
	if meter.positionBytes() != 100 || meter.rate(time.Now()) != 0 {
		t.Fatalf("fresh meter position=%d rate=%f", meter.positionBytes(), meter.rate(time.Now()))
	}
	meter.add(0)
	meter.add(-1)
	if meter.BytesSent != 0 {
		t.Fatalf("non-positive add changed bytes=%d", meter.BytesSent)
	}
	meter.add(500)
	if meter.BytesSent != 500 || meter.positionBytes() != 600 {
		t.Fatalf("add bytes sent=%d position=%d", meter.BytesSent, meter.positionBytes())
	}
	now := time.Now()
	meter.samples = []streamSample{
		{At: now.Add(-9 * time.Second), Bytes: 100},
		{At: now.Add(-2 * time.Second), Bytes: 500},
	}
	if rate := meter.rate(now); rate < 249 || rate > 251 {
		t.Fatalf("sliding rate=%f want 250", rate)
	}
	if rate := meter.rate(now.Add(10 * time.Second)); rate != 0 {
		t.Fatalf("pruned rate=%f want 0", rate)
	}
	// unregister transfers bytes to the matching session once; duplicate unregister is a no-op.
	a.unregisterStream(meter)
	a.unregisterStream(meter)
	streamSession := a.current("dev-stream")
	if streamSession == nil || streamSession.BytesTransferred != 500 || !streamSession.LocalStreamed {
		t.Fatalf("unregister transfer=%+v", streamSession)
	}
	if _, ms := a.snapshot(); len(ms) != 0 {
		t.Fatalf("meters after unregister=%d", len(ms))
	}

	// A stream for another unit marks local without adding bytes to the current session.
	a.reportStart("dev-stream", 6, clientA, unitA)
	other := a.registerStream("dev-stream", streamKindPlay, 6, unitB, &fileID, "ep.mkv", 1000, clientA, 0, nil)
	other.add(300)
	a.unregisterStream(other)
	if cur := a.current("dev-stream"); cur == nil || cur.BytesTransferred != 500 || !cur.LocalStreamed {
		t.Fatalf("mismatched stream transfer=%+v", cur)
	}
	// Download streams are listed but never mark playback sessions local.
	a.reportStop("dev-download")
	download := a.registerStream("dev-download", streamKindDownload, 6, unitA, &fileID, "movie.mkv", 1000, clientA, 0, nil)
	if _, ms := a.snapshot(); len(ms) != 1 {
		t.Fatalf("download meter not listed")
	}
	a.unregisterStream(download)

	// reset clears all registry state.
	a.reset()
	if a.hasSession("dev-stream") || len(a.endedUntil) != 0 {
		t.Fatal("reset should clear sessions and ended windows")
	}
	if sessions, meters := a.snapshot(); len(sessions) != 0 || len(meters) != 0 {
		t.Fatal("reset should clear meters")
	}

	// Nil receiver guards.
	var nilAct *playbackActivity
	nilAct.reset()
	nilAct.endDevice("x")
	nilAct.reportStart("x", 1, clientA, unitA)
	nilAct.reportProgress("x", 1, clientA, unitA, &pos, nil)
	nilAct.restoreSession("x", 1, clientA, unitA, nil, nil)
	nilAct.reportStop("x")
	if nilAct.current("x") != nil || nilAct.hasSession("x") {
		t.Fatal("nil registry should have no sessions")
	}
	if m := nilAct.registerStream("x", streamKindPlay, 1, unitA, nil, "", 0, clientA, 0, nil); m == nil {
		t.Fatal("nil registry registerStream should return meter")
	}
	nilAct.unregisterStream(nil)
	if sessions, meters := nilAct.snapshot(); sessions != nil || meters != nil {
		t.Fatal("nil registry snapshot should be nil")
	}
}

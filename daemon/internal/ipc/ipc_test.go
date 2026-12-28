package ipc

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/sandbox"
	"github.com/mevarx/locus/daemon/internal/store"
)

func TestIPCServerSyncCatchupLiveStreamAndStaleSocket(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir, err := os.MkdirTemp("", "loc-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "locusd.sock")
	// Plant a stale file at sockPath to verify recovery.
	if err := os.WriteFile(sockPath, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale socket file: %v", err)
	}

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	if _, err := st.EnsureDefaultBot(ctx, dir); err != nil {
		t.Fatalf("EnsureDefaultBot: %v", err)
	}
	runner, _ := sandbox.NewRunner(ctx, nil)
	reg := runtime.NewRegistry()
	runtime.RegisterBuiltinTools(reg, runner)
	eng := runtime.NewEngine(st, &runtime.DemoLLMClient{}, reg, nil, runtime.Config{Workers: 1})
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	srv := NewServer(sockPath, st, eng, nil)
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen with stale socket: %v", err)
	}
	go func() { _ = srv.Serve(ctx) }()
	defer srv.Close()

	// Append an event before connecting so catchup picks it up.
	ev0, err := st.AppendEvent(ctx, "task.state", "thr-ipc", map[string]any{"status": "queued"})
	if err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	client, err := Dial(sockPath, 2*time.Second)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()

	if err := client.Send("ping", map[string]any{}); err != nil {
		t.Fatalf("Send ping: %v", err)
	}
	pong, err := client.NextEnvelope()
	if err != nil || pong.Kind != "pong" {
		t.Fatalf("expected pong, got %+v err=%v", pong, err)
	}

	if err := client.Send("sync.request", map[string]any{"last_seen_seq": 0, "thread_id": "thr-ipc"}); err != nil {
		t.Fatalf("Send sync.request: %v", err)
	}
	catchup, err := client.NextEnvelope()
	if err != nil || catchup.Kind != "sync.catchup" {
		t.Fatalf("expected sync.catchup, got %+v err=%v", catchup, err)
	}
	var payload struct {
		LastSeenSeq int64            `json:"last_seen_seq"`
		Events      []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(catchup.Payload, &payload); err != nil {
		t.Fatalf("unmarshal catchup: %v", err)
	}
	if payload.LastSeenSeq < ev0.Seq || len(payload.Events) == 0 {
		t.Fatalf("expected catchup events >= %d, got %+v", ev0.Seq, payload)
	}

	// Live fan-out event must arrive with seq > ev0.Seq.
	ev1, err := st.AppendEvent(ctx, "task.state", "thr-ipc", map[string]any{"status": "running"})
	if err != nil {
		t.Fatalf("AppendEvent live: %v", err)
	}
	live, err := client.NextEnvelope()
	if err != nil || live.Seq != ev1.Seq || live.Kind != "task.state" {
		t.Fatalf("expected live event seq=%d, got %+v err=%v", ev1.Seq, live, err)
	}
}

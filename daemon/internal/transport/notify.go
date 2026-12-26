package transport

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mevarx/locus/daemon/internal/store"
)

// Notifier dispatches zero-payload wakeup webhooks to UnifiedPush / ntfy
// whenever a task parks in waiting_approval, waiting_takeover, or a routine degrades.
// Sensitive data (task text, tool args, secrets) is NEVER included in the webhook body.
type Notifier struct {
	webhookURL string
	store      *store.Store
	client     *http.Client
	logger     *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
}

func NewNotifier(st *store.Store, webhookURL string, logger *slog.Logger) *Notifier {
	if logger == nil {
		logger = slog.Default()
	}
	return &Notifier{
		webhookURL: strings.TrimSpace(webhookURL),
		store:      st,
		client:     &http.Client{Timeout: 5 * time.Second},
		logger:     logger,
	}
}

func (n *Notifier) Start(parent context.Context) {
	if n.webhookURL == "" {
		return
	}
	n.ctx, n.cancel = context.WithCancel(parent)
	_, ch, unsub := n.store.Subscribe()
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		defer unsub()
		for {
			select {
			case <-n.ctx.Done():
				return
			case ev, ok := <-ch:
				if !ok {
					return
				}
				if ev.Kind == "approval.request" || ev.Kind == "takeover.request" || ev.Kind == "routine.degraded" {
					n.sendWake(n.ctx, ev.Kind)
				}
			}
		}
	}()
}

func (n *Notifier) sendWake(ctx context.Context, kind string) {
	// Zero-payload wakeup: contains no task text, tool arguments, diffs, or secrets.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.webhookURL, bytes.NewReader([]byte(`{"v":"locus.v1","wake":true}`)))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Locus-Wake", kind)
	resp, err := n.client.Do(req)
	if err != nil {
		n.logger.Warn("unifiedpush/ntfy wakeup failed", "err", err)
		return
	}
	_ = resp.Body.Close()
}

func (n *Notifier) Stop() {
	n.once.Do(func() {
		if n.cancel != nil {
			n.cancel()
		}
		n.wg.Wait()
	})
}

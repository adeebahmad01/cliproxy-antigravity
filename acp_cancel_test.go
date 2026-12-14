package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestACPDisconnectRetention(t *testing.T) {
	for _, reason := range []string{"cancelled", "end_turn"} {
		t.Run(reason, func(t *testing.T) {
			useTempModelCache(t)
			t.Setenv("ACP_CANCEL_REASON", reason)
			cfg, _, _, _ := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "acp@example.com")
			plan := func(s string) *acpPlan {
				p, e := planACP(rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"` + s + `"}]}`)}, agyOptions{}, cfg)
				if e != nil {
					t.Fatal(e)
				}
				t.Cleanup(p.release)
				return p
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _, err := runACP(ctx, cfg, agyOptions{}, plan("next"), func(acpUpdate) error { return errors.New("gone") }, nil, nil)
			if err != errACPClientGone {
				t.Fatalf("disconnect: %v", err)
			}
			if plan("changed").reuse != nil {
				t.Fatal("reused edited turn")
			}
			if plan("ne xt").reuse != nil {
				t.Fatal("reused whitespace-edited turn")
			}
			p := plan("next")
			if (p.reuse != nil) != (reason == "cancelled") {
				t.Fatalf("unexpected reuse for %s", reason)
			}
			if p.reuse != nil {
				p.reuse.client.closeSession(p.reuse.sessionID)
			}
		})
	}
}

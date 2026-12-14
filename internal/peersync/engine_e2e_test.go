package peersync

import (
	"context"
	"testing"
	"time"

	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/domain"
	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/proxy"
	"github.com/Muriel-Gasparini/antigravity-account-switcher/internal/store/sqlite"
	"path/filepath"
)

type engineStore struct{ e *proxy.FailoverEngine }

func (s engineStore) ExportMarks(ctx context.Context) []Mark {
	var out []Mark
	for _, m := range s.e.ExportMarks(ctx) {
		out = append(out, Mark{m.Email, m.Key, m.Until, m.Since})
	}
	return out
}

func (s engineStore) ImportMarks(ctx context.Context, marks []Mark) int {
	var in []proxy.SharedMark
	for _, m := range marks {
		in = append(in, proxy.SharedMark{Email: m.Email, Key: m.Key, Until: m.Until, Since: m.Since})
	}
	return s.e.ImportMarks(ctx, in)
}

// Two machines, same Google accounts (different local IDs): what one learns, the other uses.
func TestTwoMachinesShareExhaustion(t *testing.T) {
	ctx := context.Background()
	mkRepo := func(prefix string) *sqlite.AccountRepository {
		db, err := sqlite.Open(filepath.Join(t.TempDir(), prefix+"pool.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		r := sqlite.NewAccountRepository(db)
		now := time.Now().UTC()
		for i, e := range []string{"u@x", "h1@x", "s1@x"} {
			_ = r.Create(ctx, &domain.Account{ID: prefix + e, Email: e, AccessToken: "t", Status: domain.AccountStatusActive, IsActive: i == 2, UpdatedAt: now})
		}
		return r
	}
	repoA, repoB := mkRepo("A-"), mkRepo("B-")
	opts := func() []proxy.FailoverOption {
		return []proxy.FailoverOption{proxy.WithAccountPriority([]string{"u@x", "h1@x"})}
	}

	aAddr, bAddr := freeAddr(t), freeAddr(t)
	var syncA *Syncer
	engA := proxy.NewFailoverEngine(repoA, nil, nil, append(opts(), proxy.WithMarkListener(func(m proxy.SharedMark) {
		syncA.Publish(Mark{m.Email, m.Key, m.Until, m.Since})
	}))...)
	engB := proxy.NewFailoverEngine(repoB, nil, nil, opts()...)

	syncA, _ = New(Config{Listen: aAddr, Token: tok, Peers: []string{"http://" + bAddr}, PullInterval: time.Hour}, engineStore{engA})
	syncB, _ := New(Config{Listen: bAddr, Token: tok, Peers: []string{"http://" + aAddr}, PullInterval: time.Hour}, engineStore{engB})
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := syncA.Start(cctx); err != nil {
		t.Fatal(err)
	}
	if err := syncB.Start(cctx); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); syncA.Stop(ctx); syncB.Stop(ctx) }()

	uB, _ := repoB.GetByID(ctx, "B-u@x")
	if acc, _ := engB.PickAccount(ctx, uB, "claude-opus-5-5-high"); acc.Email != "u@x" {
		t.Fatalf("before any failure machine B prefers u, got %s", acc.Email)
	}

	// Machine A hits the Claude limit on u.
	uA, _ := repoA.GetByID(ctx, "A-u@x")
	engA.HandleExhaustion(ctx, uA, "claude-opus-5-5-high")

	// Machine B learns it without ever trying u itself.
	waitFor(t, func() bool {
		acc, _ := engB.PickAccount(ctx, uB, "claude-opus-5-5-high")
		return acc.Email == "h1@x"
	})
}

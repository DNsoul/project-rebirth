package splitdns

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// slow answers like the resolver it holds, after a while or not at all.
type slow struct {
	Resolver
	after time.Duration
}

func (s slow) Query(ctx context.Context, name string, q dnsmessage.Type) (*dnsmessage.Message, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(s.after):
		return s.Resolver.Query(ctx, name, q)
	}
}

func TestASilentUpstreamDoesNotHoldUpTheOther(t *testing.T) {
	for _, silent := range []string{"primary", "secondary"} {
		r := newRig(t)
		r.both("site.com", "142.250.1.1")
		if silent == "primary" {
			r.srv.cfg.Primary = slow{r.primary, time.Minute}
		} else {
			r.srv.cfg.Secondary = slow{r.secondary, time.Minute}
		}
		start := time.Now()
		msg := r.ask(t, "site.com", dnsmessage.TypeA)
		if took := time.Since(start); took > 900*time.Millisecond {
			t.Errorf("%s silent: the answer took %s", silent, took)
		}
		if msg.RCode != dnsmessage.RCodeSuccess || len(answerAddrs(msg)) != 1 {
			t.Errorf("%s silent: rcode %v, %v", silent, msg.RCode, answerAddrs(msg))
		}
	}
}

// Local addresses alone do not settle that a site is local: the other view is
// what shows that part of it is abroad, and it is waited for longer.
func TestALateForeignViewStillSendsTheSiteThroughTheTunnel(t *testing.T) {
	r := newRig(t)
	r.primary.a["mixed.ru"] = []string{"77.88.55.88"}
	r.secondary.a["mixed.ru"] = []string{"142.250.1.1"}
	r.srv.cfg.Secondary = slow{r.secondary, 500 * time.Millisecond}
	res, err := r.srv.resolve(context.Background(), "mixed.ru")
	if err != nil {
		t.Fatal(err)
	}
	if res.decision.Verdict != Tunnel {
		t.Errorf("went %v: %s", res.decision.Verdict, res.decision.Reason)
	}
}

func TestExpireRemovesTheTranslationToo(t *testing.T) {
	r := newRig(t)
	r.both("site.com", "142.250.1.1")
	fake := answerAddrs(r.ask(t, "site.com", dnsmessage.TypeA))[0]
	if err := r.srv.Expire(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.pool.Lookup(netip.MustParseAddr(fake)); ok {
		t.Error("the mapping is still in the pool")
	}
	if _, ok := r.mapper.table[netip.MustParseAddr(fake)]; ok {
		t.Error("the translation is still installed")
	}
}

// Removing old translations takes a program each, and there can be hundreds: an
// answer must not wait for all of them.
func TestExpireLetsAnswersThroughBetweenRemovals(t *testing.T) {
	r := newRig(t)
	const old = 40
	for i := 1; i <= old; i++ {
		if _, err := r.pool.Assign(netip.AddrFrom4([4]byte{8, 8, 8, byte(i)})); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(30 * time.Millisecond)
	cutoff := time.Now()
	time.Sleep(30 * time.Millisecond)
	slow := &slowMapper{started: make(chan struct{}, old)}
	r.srv.cfg.Mapper = slow
	expired := make(chan error, 1)
	go func() { expired <- r.srv.Expire(cutoff) }()

	<-slow.started
	if _, err := r.srv.standIns("site.com", []netip.Addr{netip.MustParseAddr("142.250.1.1")}); err != nil {
		t.Fatal(err)
	}
	if n := slow.deleted.Load(); n > old/2 {
		t.Errorf("the answer waited for %d removals of %d", n, old)
	}
	if err := <-expired; err != nil {
		t.Error(err)
	}
	if n := slow.deleted.Load(); n != old {
		t.Errorf("%d translations were removed, want %d", n, old)
	}
	if n := r.pool.Len(); n != 1 {
		t.Errorf("%d mappings are left, want the new one", n)
	}
}

// slowMapper takes as long over a removal as a program does.
type slowMapper struct {
	started chan struct{}
	deleted atomic.Int32
}

func (*slowMapper) Add(netip.Addr, netip.Addr) error { return nil }
func (m *slowMapper) Delete(netip.Addr) error {
	m.started <- struct{}{}
	time.Sleep(5 * time.Millisecond)
	m.deleted.Add(1)
	return nil
}

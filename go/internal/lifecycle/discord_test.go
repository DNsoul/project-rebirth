package lifecycle

import (
	"context"
	"errors"
	"slices"
	"testing"

	"awgrotator/internal/fleet"
	"awgrotator/internal/node"
)

func discordOn(t *testing.T, m *Manager, on bool) {
	t.Helper()
	if res := apply(t, m, Action{Kind: ActPolicy, Discord: &on}); res.Err != nil {
		t.Fatal(res.Err)
	}
}

func hasDiscord(allowed []string) bool {
	for _, n := range node.DiscordNets {
		if !slices.Contains(allowed, n) {
			return false
		}
	}
	return true
}

func savedBody(t *testing.T, h *fakeHost) *fleet.ConfigBody {
	t.Helper()
	if h.written == nil {
		t.Fatal("the saved configuration was never rewritten")
	}
	b, err := fleet.ParseBody(h.written)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTurningDiscordVoiceOnRepublishesWithItsNetworksAndSavesIt(t *testing.T) {
	r := newRig(t)
	r.host.body = heartbeatBody(t, r.cfg.IP)
	r.pub.current = &fleet.ConfigBody{Endpoint: r.cfg.IP + ":4000"}
	m := started(t, r)
	tick(t, m)
	if r.ev.count("publish") != 0 {
		t.Fatal("published although nothing changed")
	}

	discordOn(t, m, true)
	if r.ev.count("publish") != 1 {
		t.Fatalf("%d publications after turning it on, want 1 at once", r.ev.count("publish"))
	}
	got := r.pub.published[0].AllowedIPs
	if got[0] != "198.18.0.0/15" || !hasDiscord(got) {
		t.Errorf("published routes %v", got)
	}
	if !hasDiscord(savedBody(t, r.host).AllowedIPs) {
		t.Error("the saved copy still has the old routes: the heartbeat would put them back")
	}
	if !r.cfg.Policy.DiscordVoice || !m.Snapshot().DiscordVoice {
		t.Error("the policy or the snapshot does not say it is on")
	}

	// Nothing more to do once the saved copy agrees.
	r.host.body = r.host.written
	tick(t, m)
	if r.ev.count("publish") != 1 {
		t.Error("published again although nothing changed")
	}

	discordOn(t, m, false)
	if r.ev.count("publish") != 2 {
		t.Fatal("turning it off did not republish")
	}
	if got := r.pub.published[1].AllowedIPs; !slices.Equal(got, []string{"198.18.0.0/15"}) {
		t.Errorf("routes after turning it off: %v", got)
	}
}

func TestAFailedRepublicationOfRoutesIsTriedAgainAtTheNextPass(t *testing.T) {
	r := newRig(t)
	r.host.body = heartbeatBody(t, r.cfg.IP)
	r.pub.current = &fleet.ConfigBody{Endpoint: r.cfg.IP + ":4000"}
	m := started(t, r)

	r.pub.publishErr = errors.New("GitHub is down")
	discordOn(t, m, true)
	if r.host.written != nil {
		t.Fatal("saved new routes that were never published")
	}
	r.pub.publishErr = nil
	tick(t, m)
	if len(r.pub.published) != 1 || !hasDiscord(r.pub.published[0].AllowedIPs) {
		t.Fatalf("not republished at the next pass: %v", r.pub.published)
	}
}

func TestAReplacedServerDoesNotPublishRoutes(t *testing.T) {
	r := newRig(t)
	r.host.body = heartbeatBody(t, r.cfg.IP)
	r.pub.current = &fleet.ConfigBody{Endpoint: "198.51.100.9:4000"}
	m := started(t, r)

	discordOn(t, m, true)
	tick(t, m)
	if r.ev.count("publish") != 0 {
		t.Fatal("a server that is no longer published overwrote the configuration")
	}
	if !r.cfg.Policy.DiscordVoice {
		t.Error("the setting itself was not kept")
	}
}

func TestTheDiscordSettingSurvivesASaveAndReload(t *testing.T) {
	r := newRig(t)
	r.host.body = heartbeatBody(t, r.cfg.IP)
	r.pub.current = &fleet.ConfigBody{Endpoint: r.cfg.IP + ":4000"}
	path := t.TempDir() + "/manager.json"
	if err := r.cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	m := r.manager()
	m.ConfigPath = path
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	discordOn(t, m, true)
	back, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Policy.DiscordVoice {
		t.Error("the setting was not written to the configuration file")
	}
}

func TestASuccessorIsPlannedWithDiscordWhenThePolicyAsks(t *testing.T) {
	r := newRig(t)
	r.cfg.Policy.DiscordVoice = true
	// PlanFunc itself needs the network for RIPE; the part that matters is the
	// same call the engine's plan makes.
	got := withDiscordFor(r.cfg, []string{"198.18.0.0/15", "91.108.4.0/22"})
	if !hasDiscord(got) || got[1] != "91.108.4.0/22" {
		t.Errorf("planned routes %v", got)
	}
}

package lifecycle

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"awgrotator/internal/cloud"
	"awgrotator/internal/deploy"
	"awgrotator/internal/fleet"
)

// lostAnswer is a publisher whose upload lands and whose answer does not.
type lostAnswer struct{ *fakePub }

func (p lostAnswer) PublishConfig(ctx context.Context, b *fleet.ConfigBody) (uint64, error) {
	_, _ = p.fakePub.PublishConfig(ctx, b)
	return 0, errors.New("upload: no answer in time")
}

// The apps have been told about the new server although publishing it reported
// a failure. Removing it would leave them with the address of a machine that is
// gone.
func TestAPublicationWhoseAnswerWasLostIsCarriedThrough(t *testing.T) {
	r := newRig(t)
	r.eng.Pub = lostAnswer{r.pub}

	res, err := r.eng.Move(context.Background(), MoveRequest{Trigger: TriggerCommand})
	if err != nil {
		t.Fatalf("the move was given up although the apps use the new server: %v", err)
	}
	if ids := r.cloud.deletedIDs(); len(ids) != 0 {
		t.Fatalf("deleted %v", ids)
	}
	if a := lastAttempt(r); a.State != StatePublished || a.InstanceID != res.InstanceID {
		t.Errorf("the attempt is %s for %s", a.State, a.InstanceID)
	}
}

// When it cannot be told, nothing is deleted, and the next pass settles it.
func TestAPublicationThatCannotBeCheckedIsLeftForLater(t *testing.T) {
	r := newRig(t)
	r.pub.publishErr = errors.New("github is down")
	r.pub.currentErr = errors.New("github is down")
	if _, err := r.eng.Move(context.Background(), MoveRequest{Trigger: TriggerCommand}); err == nil {
		t.Fatal("a failed publish counted as success")
	}
	if ids := r.cloud.deletedIDs(); len(ids) != 0 {
		t.Fatalf("deleted %v without knowing whether the apps use it", ids)
	}

	r.pub.currentErr = nil // readable again: the old server is still the published one
	if err := r.eng.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertOnlyDeleted(t, r, "new-1")
	if a := lastAttempt(r); a.State != StateFailed || !strings.Contains(a.Error, "github is down") {
		t.Errorf("the attempt is %s: %s", a.State, a.Error)
	}
}

// A place that stays out of reach must not hold the manager up for good.
func TestAnUnfinishedMoveIsSettledWithoutAPlaceThatIsGone(t *testing.T) {
	r := newRig(t)
	r.cloud.add(vultrInstance("new-9"))
	r.eng.Pub = onePlaceGone{r.pub}
	if err := r.j.Begin(Attempt{ID: "a1", StartedAt: r.clock.Now().Unix(), State: StateVerified,
		InstanceID: "new-9", NewIP: "198.51.100.9"}); err != nil {
		t.Fatal(err)
	}
	if err := r.eng.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ids := r.cloud.deletedIDs(); len(ids) != 0 {
		t.Fatalf("deleted %v while a place could not be read", ids)
	}
	r.clock.Advance(unsettledFor + time.Minute)
	if err := r.eng.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertOnlyDeleted(t, r, "new-9")
}

type onePlaceGone struct{ *fakePub }

func (onePlaceGone) PointsAt(context.Context, string) (bool, error) {
	return false, errors.New("GitLab: unreachable")
}

// A server that was replaced and kept running must not replace itself: it would
// take the apps away from the server they are on.
func TestAServerTheAppsDoNotUseNeverMovesByItself(t *testing.T) {
	r := newRig(t)
	r.cfg.Policy.AutoAge = true
	r.pub.current = &fleet.ConfigBody{Endpoint: "203.0.113.99:4000"}
	r.clock.Advance(60 * 24 * time.Hour)
	m := started(t, r)
	tick(t, m)
	tick(t, m)
	if n := r.ev.count("provision"); n != 0 {
		t.Fatalf("built %d servers", n)
	}
	if !strings.Contains(m.why, "another server") {
		t.Errorf("why = %q", m.why)
	}
}

func TestAServerThatCannotTellWhetherItIsUsedStays(t *testing.T) {
	r := newRig(t)
	r.cfg.Policy.AutoAge = true
	r.pub.currentErr = errors.New("unreachable")
	r.clock.Advance(60 * 24 * time.Hour)
	m := started(t, r)
	tick(t, m)
	if r.ev.count("provision") != 0 {
		t.Error("moved without knowing whether the apps use this server")
	}
}

// A server that failed to build and could not be removed is removed later.
func TestALeftoverServerIsRemovedOnALaterPass(t *testing.T) {
	r := newRig(t)
	r.prov.dieAfterCreate = &deploy.LeftoverError{ID: "new-1", Cause: errors.New("did not come up"), Delete: errors.New("locked")}
	r.cloud.deleteErr = errors.New("locked")
	m := started(t, r)
	m.pending = &MoveRequest{Trigger: TriggerCommand}
	tick(t, m)
	tick(t, m)
	if !r.cloud.has("new-1") || lastAttempt(r).State == StateFailed {
		t.Fatalf("setup: the attempt was closed as %s with the server still there", lastAttempt(r).State)
	}

	r.cloud.deleteErr = nil
	tick(t, m)
	assertOnlyDeleted(t, r, "new-1")
	if a := lastAttempt(r); a.State != StateFailed || !strings.Contains(a.Error, "did not come up") {
		t.Errorf("the attempt is %s: %s", a.State, a.Error)
	}
	if n := r.ev.count("provision"); n != 1 {
		t.Errorf("%d servers were built", n)
	}
}

// ---- the paid month

func monthlyRig(t *testing.T, next time.Time) *rig {
	r := newRig(t)
	r.cfg.Policy.AutoAge = true
	r.cfg.Policy.AgeJitterHours = 0
	r.cfg.Billing = cloud.Monthly
	if !next.IsZero() {
		if err := r.j.Update(func(j *Journal) { j.PaidSeen = next.Unix() }); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestAMonthTheOperatorPaidForIsUsedUp(t *testing.T) {
	paid := t0.Add(60 * 24 * time.Hour)
	r := monthlyRig(t, paid)
	r.clock.Set(t0.Add(35 * 24 * time.Hour)) // past the age limit and the first month
	m := started(t, r)
	tick(t, m)
	if r.ev.count("provision") != 0 {
		t.Fatalf("left 25 days before the paid month ends: %s", m.why)
	}
	if got := m.Snapshot().NextAutoMove; !got.Equal(paid.Add(-MonthlyMargin)) {
		t.Errorf("next move %v, want %v", got, paid.Add(-MonthlyMargin))
	}

	r.clock.Set(paid.Add(-MonthlyMargin))
	tick(t, m)
	if r.ev.count("provision") != 1 {
		t.Errorf("did not leave before the next month is charged: %s", m.why)
	}
}

// The provider not answering right after a restart is no reason to leave: a
// server that still runs after its month has been paid for.
func TestAMonthlyServerStaysWhenTheProviderDoesNotSay(t *testing.T) {
	r := monthlyRig(t, time.Time{})
	r.clock.Set(t0.Add(35 * 24 * time.Hour))
	m := started(t, r)
	m.Accounts = &fakeAccounts{err: errors.New("down")}
	tick(t, m)
	if r.ev.count("provision") != 0 {
		t.Errorf("left: %s", m.why)
	}
}

func TestAnUnpaidSecondMonthIsStillLeftInTime(t *testing.T) {
	r := monthlyRig(t, t0.Add(cloud.PaidPeriod))
	r.clock.Set(t0.Add(cloud.PaidPeriod - MonthlyMargin))
	m := started(t, r)
	tick(t, m)
	if r.ev.count("provision") != 1 {
		t.Errorf("stayed into a month nobody paid for: %s", m.why)
	}
}

// ---- the certificate

func TestTheCertificateIsRemindedOncePerStep(t *testing.T) {
	r := newRig(t)
	m := r.manager()
	m.current = true
	events := collect(m)
	end := time.Unix(r.cfg.Cert.NotAfter, 0)
	noon := func(daysLeft int) time.Time {
		d := end.Add(-time.Duration(daysLeft) * 24 * time.Hour).In(msk)
		return time.Date(d.Year(), d.Month(), d.Day(), 10, 0, 0, 0, msk)
	}
	days := func() (out []int) {
		for _, e := range *events {
			if e.Kind == EventCert {
				out = append(out, e.Days)
			}
		}
		return out
	}

	m.noteCert(noon(100))
	if len(days()) != 0 {
		t.Fatalf("reminded a hundred days ahead: %v", days())
	}
	m.noteCert(noon(50))
	m.noteCert(noon(45))
	if len(days()) != 1 {
		t.Fatalf("reminders = %v, want one", days())
	}
	night := noon(20)
	m.noteCert(time.Date(night.Year(), night.Month(), night.Day(), 3, 0, 0, 0, msk))
	if len(days()) != 1 {
		t.Fatal("reminded at night")
	}
	m.noteCert(noon(20))
	m.noteCert(noon(-2))
	if got := days(); len(got) != 3 || got[2] != 0 {
		t.Fatalf("reminders = %v", got)
	}
}

// ---- what is told to everybody

func TestAFailedMovePublishesNoAddress(t *testing.T) {
	s := SummaryOf(&Attempt{State: StateFailed, Error: "ssh to 198.51.100.7 did not come up: dial tcp 198.51.100.7:22: timeout"})
	if strings.Contains(s.Error, "198.51") || !strings.Contains(s.Error, "did not come up") {
		t.Errorf("the status says %q", s.Error)
	}
}

// A server that cannot be removed holds back the next move and nothing else:
// there are people on this one.
func TestALeftoverServerDoesNotStopTheManager(t *testing.T) {
	r := newRig(t)
	r.prov.dieAfterCreate = &deploy.LeftoverError{ID: "new-1", Cause: errors.New("did not come up"), Delete: errors.New("api down")}
	r.cloud.deleteErr = errors.New("api down")
	m := started(t, r)
	m.pending = &MoveRequest{Trigger: TriggerCommand}
	tick(t, m)

	r.prov.dieAfterCreate = nil
	r.host.running = false
	statuses := r.ev.count("status")
	m.pending = &MoveRequest{Trigger: TriggerCommand}
	for i := 0; i < 24; i++ {
		r.clock.Advance(time.Hour)
		tick(t, m)
	}
	if r.host.restarts == 0 {
		t.Error("the tunnel died and was not started again")
	}
	if r.ev.count("status") == statuses {
		t.Error("no status was published for a day")
	}
	if n := r.ev.count("provision"); n != 1 {
		t.Errorf("%d servers were built with one of them not cleared up", n)
	}

	// Once it is gone, the move the operator asked for meanwhile is made.
	r.cloud.deleteErr = nil
	tick(t, m)
	tick(t, m)
	if n := r.ev.count("provision"); n != 2 {
		t.Errorf("provisions = %d: the operator's move was forgotten", n)
	}
}

// While it is not known whether the apps were sent to the new server, this one
// must not publish itself again over it.
func TestAnUnknownPublicationIsNotPublishedOver(t *testing.T) {
	for state, want := range map[string]bool{StateStarted: false, StateProvisioned: true, StateVerified: true, StateFailed: false} {
		r := newRig(t)
		if err := r.j.Begin(Attempt{ID: "a1", StartedAt: r.clock.Now().Unix(), State: state, InstanceID: "new-9", NewIP: "198.51.100.9"}); err != nil {
			t.Fatal(err)
		}
		if got := r.manager().mayBePublished(); got != want {
			t.Errorf("%s: mayBePublished = %v", state, got)
		}
	}

	r := newRig(t)
	r.cloud.add(vultrInstance("new-9"))
	r.eng.Pub = onePlaceGone{r.pub}
	if err := r.j.Begin(Attempt{ID: "a1", StartedAt: r.clock.Now().Unix(), State: StateVerified, InstanceID: "new-9", NewIP: "198.51.100.9"}); err != nil {
		t.Fatal(err)
	}
	m := started(t, r)
	if err := r.j.Update(func(j *Journal) { j.LastHeartbeatAt = t0.Add(-30 * 24 * time.Hour).Unix() }); err != nil {
		t.Fatal(err)
	}
	r.host.body = heartbeatBody(t, r.cfg.IP)
	tick(t, m)
	if n := r.ev.count("publish"); n != 0 {
		t.Errorf("published its own configuration %d times", n)
	}
}

// The provider says the month is over and nobody has paid: leaving is tried
// until it works, not put off for a month that was never bought.
func TestAnOverdueServerGoesOnTryingToLeave(t *testing.T) {
	due := t0.Add(cloud.PaidPeriod)
	r := monthlyRig(t, due)
	r.prov.err = errors.New("no provider answers")
	r.clock.Set(due.Add(3 * time.Hour))
	m := started(t, r)
	m.Accounts = &fakeAccounts{a: cloud.Account{NextPayment: due}}
	tick(t, m)
	if r.ev.count("provision") != 1 {
		t.Fatalf("stayed on a server nobody paid for: %s", m.why)
	}
	if got := m.Snapshot().PaidUntil; !got.Equal(due) {
		t.Errorf("shown as paid until %v, the provider said %v", got, due)
	}
}

func TestAServerThatPaysForItselfStaysPastItsDate(t *testing.T) {
	due := t0.Add(cloud.PaidPeriod)
	r := monthlyRig(t, due)
	r.clock.Set(due.Add(3 * time.Hour))
	m := started(t, r)
	m.Accounts = &fakeAccounts{a: cloud.Account{NextPayment: due, AutoRenew: true}}
	tick(t, m)
	if r.ev.count("provision") != 0 {
		t.Errorf("left: %s", m.why)
	}
}

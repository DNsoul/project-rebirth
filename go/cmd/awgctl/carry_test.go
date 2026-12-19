package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"awgrotator/internal/enroll"
	"awgrotator/internal/lifecycle"
	"awgrotator/internal/node"
	"awgrotator/internal/store"
	"awgrotator/internal/telegram"
)

func TestCarryTakesWhatChecksOutAndLeavesTheRest(t *testing.T) {
	files := map[string]string{
		enroll.DefaultRegistryPath: `{"version":1,"devices":[]}`,
		enroll.DefaultAccessPath:   `{"version":99}`,
		node.DefaultDirectPath:     "steamcontent.com",
	}
	var said []string
	got := carry(func(p string) (string, error) {
		if p == node.DefaultUsagePath {
			return "", errors.New("permission denied")
		}
		return files[p], nil
	}, func(f string, a ...any) { said = append(said, f) })

	var paths []string
	for _, f := range got {
		paths = append(paths, f.Path)
	}
	if strings.Join(paths, " ") != enroll.DefaultRegistryPath+" "+node.DefaultDirectPath {
		t.Errorf("carried %v", paths)
	}
	if len(said) != 2 {
		t.Errorf("%d files were left behind without a word about each", 2-len(said))
	}
}

func TestTheCertificateIsRenewedWellBeforeItRunsOut(t *testing.T) {
	st, err := store.New()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cert, err := st.NewCert(certLifetime, now)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &lifecycle.Config{Cert: cert}
	if _, renewed, err := renewedCert(st, cfg, now.Add(30*24*time.Hour)); err != nil || renewed {
		t.Errorf("a fresh certificate: renewed %v, %v", renewed, err)
	}
	later := now.Add(300 * 24 * time.Hour)
	got, renewed, err := renewedCert(st, cfg, later)
	if err != nil || !renewed || got.ServerPub != cert.ServerPub || got.NotAfter != later.Add(certLifetime).Unix() {
		t.Errorf("renewed %v, %v: %+v", renewed, err, got)
	}
	other, err := store.New()
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := renewedCert(other, cfg, later); err == nil || got != cert {
		t.Error("a certificate for another key was put in place")
	}
}

type fakeUpdates struct{ old, fresh []telegram.Update }

func (f *fakeUpdates) GetUpdates(_ context.Context, offset int64, _ time.Duration) ([]telegram.Update, error) {
	if offset == -1 {
		return f.old, nil
	}
	var out []telegram.Update
	for _, u := range append(append([]telegram.Update(nil), f.old...), f.fresh...) {
		if u.UpdateID >= offset {
			out = append(out, u)
		}
	}
	return out, nil
}

func TestAMessageFromBeforeTheQuestionDoesNotMakeAnOwner(t *testing.T) {
	from := func(update, user int64) telegram.Update {
		return telegram.Update{UpdateID: update, Message: &telegram.Message{
			From: &telegram.User{ID: user}, Chat: telegram.Chat{ID: user, Type: "private"}}}
	}
	got, err := firstWriter(context.Background(), &fakeUpdates{
		old: []telegram.Update{from(5, 666)}, fresh: []telegram.Update{from(6, 1001)}}, time.Second)
	if err != nil || got.ID != 1001 {
		t.Errorf("the owner is %d, %v", got.ID, err)
	}
}

func TestOnlyAYesIsAYes(t *testing.T) {
	for in, want := range map[string]bool{"да\n": true, " Y \r\n": true, "нет\n": false, "\n": false, "": false} {
		if saidYes(strings.NewReader(in)) != want {
			t.Errorf("%q: want %v", in, want)
		}
	}
}

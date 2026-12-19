package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"awgrotator/internal/cloud"
	"awgrotator/internal/fleet"
)

// neverReady creates servers that do not come up, and refuses to delete one
// the first times it is asked.
type neverReady struct {
	cloud.Provider
	refuse  int
	deletes int
}

func (*neverReady) Name() string { return "fake" }
func (*neverReady) Create(context.Context, cloud.Spec) (*cloud.Server, error) {
	return &cloud.Server{ID: "srv-1"}, nil
}
func (*neverReady) Get(context.Context, string) (*cloud.Server, error) {
	return nil, errors.New("not yet")
}
func (p *neverReady) Delete(_ context.Context, id string) error {
	p.deletes++
	if id != "srv-1" {
		return errors.New("wrong server")
	}
	if p.refuse > 0 {
		p.refuse--
		return errors.New("locked")
	}
	return nil
}

func provisionUnready(t *testing.T, p *neverReady) error {
	t.Helper()
	old := cleanupPause
	cleanupPause = time.Millisecond
	t.Cleanup(func() { cleanupPause = old })
	gen, err := fleet.NewGeneration(fleet.GenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = Provision(ctx, p, Request{Location: "x", Binary: []byte{1}, Config: gen.Node}, func(string, ...any) {})
	if err == nil {
		t.Fatal("a server that never came up counted as built")
	}
	return err
}

func TestAServerThatNeverComesUpIsRemoved(t *testing.T) {
	p := &neverReady{refuse: 2} // locked while it is still being installed
	err := provisionUnready(t, p)
	var left *LeftoverError
	if errors.As(err, &left) || p.deletes != 3 {
		t.Errorf("after %d deletes: %v", p.deletes, err)
	}
}

func TestAServerThatCannotBeRemovedIsNamed(t *testing.T) {
	err := provisionUnready(t, &neverReady{refuse: 1000})
	var left *LeftoverError
	if !errors.As(err, &left) || left.ID != "srv-1" || !strings.Contains(err.Error(), "srv-1") {
		t.Errorf("the leftover is not named: %v", err)
	}
}

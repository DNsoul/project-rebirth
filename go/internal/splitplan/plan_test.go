package splitplan

import (
	"slices"
	"testing"

	"awgrotator/internal/node"
)

func TestDiscordNetworksAreAddedAndTakenOutKeepingTheRest(t *testing.T) {
	base := []string{"198.18.0.0/15", "91.108.4.0/22"}
	on := WithDiscord(base, true)
	if !slices.Equal(on, append(slices.Clone(base), node.DiscordNets...)) {
		t.Errorf("on = %v", on)
	}
	if again := WithDiscord(on, true); !slices.Equal(again, on) {
		t.Errorf("turning it on twice gave %v", again)
	}
	if off := WithDiscord(on, false); !slices.Equal(off, base) {
		t.Errorf("off = %v", off)
	}
	if !slices.Equal(base, []string{"198.18.0.0/15", "91.108.4.0/22"}) {
		t.Error("the input was changed")
	}
	full := []string{"0.0.0.0/0"}
	if got := WithDiscord(full, true); !slices.Equal(got, full) {
		t.Errorf("a full tunnel got %v", got)
	}
}

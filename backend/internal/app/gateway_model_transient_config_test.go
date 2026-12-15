package app

import (
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/config"
)

// TestSelectionModelTransientCooldownConfig builds the shared transient state
// with cooldowns enabled and disabled.
// The configured mode must decide whether repeated failures block admission.
func TestSelectionModelTransientCooldownConfig(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		cfg := &config.Config{}
		cfg.Gateway.ModelTransientCooldownDisabled = disabled
		state := provideSelectionModelTransient(cfg)
		now := time.Now()
		for range 4 {
			state.RecordFailure(12, "synthetic", now)
		}
		if state.IsBlocked(12, "synthetic", now) == disabled {
			t.Fatalf("cooldown disabled=%v was not applied", disabled)
		}
	}
}

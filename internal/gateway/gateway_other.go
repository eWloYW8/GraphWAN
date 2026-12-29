//go:build !linux && !darwin && !windows

package gateway

import (
	"context"
	"errors"
	"github.com/eWloYW8/GraphWAN/internal/model"
)

const skipInitialEmptyApply = false

func applyPlatform(_ context.Context, _ model.ID, entries []Entry, _ bool) error {
	if automatic(entries) {
		return errors.New("automatic gateway configuration is unsupported on this platform; use off mode and configure forwarding manually")
	}
	return nil
}

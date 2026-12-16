//go:build !darwin

package netcheck

import "errors"

// Check has no detectors outside macOS yet.
func Check(string) Result { return Result{} }

func Fix(string) error { return errors.New("not available on this system") }

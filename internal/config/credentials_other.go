//go:build !linux && !windows

package config

import (
	"errors"
	"os/exec"
)

func platformUnavailable(err error) bool {
	// security returns the low byte of errSecNotAvailable (-25291).
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 53
}

package config

import (
	"errors"
	"os/exec"
	"syscall"

	"github.com/godbus/dbus/v5"
)

func platformUnavailable(err error) bool {
	var bus dbus.Error
	if errors.As(err, &bus) {
		return bus.Name == "org.freedesktop.DBus.Error.ServiceUnknown" ||
			bus.Name == "org.freedesktop.DBus.Error.NameHasNoOwner"
	}
	// Without a session bus godbus may try to start dbus-launch.
	var exit *exec.ExitError
	return errors.Is(err, syscall.ECONNREFUSED) || errors.As(err, &exit)
}

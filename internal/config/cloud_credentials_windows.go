package config

import (
	"errors"

	"golang.org/x/sys/windows"
)

func platformUnavailable(err error) bool {
	return errors.Is(err, windows.ERROR_NO_SUCH_LOGON_SESSION) ||
		errors.Is(err, windows.ERROR_SERVICE_DISABLED) || errors.Is(err, windows.ERROR_NOT_SUPPORTED)
}

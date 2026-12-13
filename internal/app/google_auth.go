package app

import (
	"errors"
	"strings"

	"github.com/maxghenis/openmessage/internal/client"
)

const googleAuthExpiredStatusMessage = "Google Messages session cookie expired; refreshing and reconnecting..."

type googleClientScopedError struct {
	cli *client.Client
	err error
}

func (e *googleClientScopedError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *googleClientScopedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// WrapGoogleClientError binds err to the Google client that produced it so
// downstream auth-expiry handling can ignore stale clients after a newer
// connection generation takes over.
func WrapGoogleClientError(cli *client.Client, err error) error {
	if err == nil || cli == nil {
		return err
	}
	return &googleClientScopedError{cli: cli, err: err}
}

// IsGoogleAuthExpiredError reports whether a Google Messages API error means
// the linked-device web cookies/session are no longer accepted by Google.
func IsGoogleAuthExpiredError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "http 401") ||
		strings.Contains(msg, "session_cookie_invalid") ||
		strings.Contains(msg, "session cookie expired") ||
		strings.Contains(msg, "invalid authentication credentials")
}

// HandleGoogleAuthExpiredError marks Google disconnected for auth-expiry errors
// so the reconnect watchdog can refresh cookies and reconnect. It deliberately
// does NOT clear the needs-repair flag: whether an expired session is
// recoverable depends on a cookie-refresh script being configured, and that
// decision lives in the watchdog (see planGoogleReconnect). Clearing it here
// would defeat the watchdog's back-off and, with no refresh script (e.g. the
// macOS app), spin a reconnect storm against Google's auth endpoint.
func (a *App) HandleGoogleAuthExpiredError(err error) bool {
	return a.HandleGoogleAuthExpiredErrorForClient(nil, err)
}

// HandleGoogleAuthExpiredErrorForClient handles an auth-expiry error produced by
// cli, ignoring stale clients that are no longer App's active Google client.
func (a *App) HandleGoogleAuthExpiredErrorForClient(cli *client.Client, err error) bool {
	if err == nil {
		return false
	}
	var scoped *googleClientScopedError
	if errors.As(err, &scoped) && scoped != nil {
		if cli == nil {
			cli = scoped.cli
		}
		if scoped == err && scoped.err != nil {
			err = scoped.err
		}
	}
	if !IsGoogleAuthExpiredError(err) {
		return false
	}
	if cli != nil {
		a.clientMu.RLock()
		current := a.Client == cli
		if !current {
			a.clientMu.RUnlock()
			return true
		}
		a.Connected.Store(false)
		firstNotification := a.googleAuthExpired.CompareAndSwap(false, true)
		a.setGoogleLastError(googleAuthExpiredStatusMessage)
		a.clientMu.RUnlock()
		a.emitStatusChange(false)
		a.Logger.Warn().Err(err).Msg("Google auth expired; marking disconnected")
		if firstNotification {
			a.reportGoogleLifecycleErrorForClient(cli, err)
		}
		return true
	}
	a.Connected.Store(false)
	firstNotification := a.googleAuthExpired.CompareAndSwap(false, true)
	a.setGoogleLastError(googleAuthExpiredStatusMessage)
	a.emitStatusChange(false)
	a.Logger.Warn().Err(err).Msg("Google auth expired; marking disconnected")
	if firstNotification {
		a.reportGoogleLifecycleError(err)
	}
	return true
}

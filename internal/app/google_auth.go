package app

import "strings"

const (
	googleAuthExpiredStatusMessage     = "Google Messages session cookie expired; refreshing and reconnecting..."
	googleAuthExpiredManualMessage     = "Google Messages session cookie expired; pair again"
	googleAuthExpiredRetryMessage      = "Google Messages session cookie expired; reconnect or pair again"
	googleConnectionLostStatusMessage  = "Google Messages connection lost; reconnecting…"
	googleSyncInterruptedStatusMessage = "Google Messages sync interrupted; reconnecting…"
)

func (a *App) googleAutoRefreshUnavailableWith(supervisor *GoogleSupervisorStatus) bool {
	a.googleRepairPaceMu.RLock()
	canRepair := a.googleCanRepair
	a.googleRepairPaceMu.RUnlock()
	if canRepair != nil && !canRepair() {
		return true
	}
	return supervisor != nil && supervisor.State == "blocked"
}

func isAuthExpiredBlock(supervisor *GoogleSupervisorStatus) bool {
	if supervisor == nil || supervisor.State != "blocked" {
		return false
	}
	return supervisor.ErrorClass == "credentials_expired" ||
		supervisor.ErrorFingerprint == "google_auth_expired" ||
		supervisor.BlockReason == "repair_failed" ||
		supervisor.BlockReason == "repair_unavailable"
}

func googleExpiredLastError(supervisor *GoogleSupervisorStatus) string {
	if supervisor != nil && supervisor.State == "blocked" &&
		supervisor.BlockReason == "repeated_failure" &&
		supervisor.ErrorClass == "credentials_expired" {
		return googleAuthExpiredRetryMessage
	}
	return googleAuthExpiredManualMessage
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

func (a *App) applyGoogleAuthExpiredStatus(setAuthExpired bool) {
	a.Connected.Store(false)
	supervisor := a.googleSupervisorSnapshot()
	if a.googleAutoRefreshUnavailableWith(supervisor) {
		a.googleNeedsRepair.Store(true)
		a.setGoogleLastError(googleExpiredLastError(supervisor))
	} else {
		if setAuthExpired {
			a.googleAuthExpired.Store(true)
		}
		a.setGoogleLastError(googleAuthExpiredStatusMessage)
	}
	a.emitStatusChange(false)
}

// HandleGoogleAuthExpiredError marks Google disconnected for auth-expiry errors
// so the reconnect watchdog can refresh cookies and reconnect. It deliberately
// does NOT clear the needs-repair flag: whether an expired session is
// recoverable depends on a cookie-refresh script being configured, and that
// decision lives in the watchdog (see planGoogleReconnect). Clearing it here
// would defeat the watchdog's back-off and, with no refresh script (e.g. the
// macOS app), spin a reconnect storm against Google's auth endpoint.
func (a *App) HandleGoogleAuthExpiredError(err error) bool {
	if !IsGoogleAuthExpiredError(err) {
		return false
	}
	firstNotification := a.googleAuthExpired.CompareAndSwap(false, true)
	a.applyGoogleAuthExpiredStatus(false)
	a.Logger.Warn().Err(err).Msg("Google auth expired; marking disconnected")
	if firstNotification {
		a.reportGoogleLifecycleError(err)
	}
	return true
}

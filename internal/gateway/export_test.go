package gateway

import "time"

// SetOpenRouterCheckTimeout shortens the key check for a test and returns a
// function that restores it.
func SetOpenRouterCheckTimeout(d time.Duration) (restore func()) {
	previous := openRouterCheckTimeout
	openRouterCheckTimeout = d
	return func() { openRouterCheckTimeout = previous }
}

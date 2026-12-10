package client

// ApplyBrowserCookies merges changed browser values into the live account
// session. Subsequent requests use the updated values through libgm's normal
// request path. The existing event handler persists the live jar.
func (c *Client) ApplyBrowserCookies(changed map[string]string) {
	auth := c.GM.AuthData
	auth.CookiesLock.Lock()
	applied := 0
	if auth.Cookies != nil {
		for name, value := range changed {
			if auth.Cookies[name] != value {
				auth.Cookies[name] = value
				applied++
			}
		}
	}
	auth.CookiesLock.Unlock()
	if applied > 0 {
		c.Logger.Info().Int("changed", applied).Msg("Applied renewed Google session cookies from Chromium")
	}
}

package client

// ApplyBrowserCookies updates cookies whose live values still match the
// previous browser read. A cookie missing from both can be added. The check
// and write share the jar lock so they preserve newer server values.
func (c *Client) ApplyBrowserCookies(previous, changed map[string]string) {
	auth := c.GM.AuthData
	auth.CookiesLock.Lock()
	applied := 0
	if auth.Cookies != nil {
		for name, value := range changed {
			if auth.Cookies[name] == previous[name] && auth.Cookies[name] != value {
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

package capture

import (
	"context"
	"errors"
	"fmt"

	"mexporter/internal/cdp"

	"mexporter/internal/session"
)

type devtoolsCookie struct {
	Name    string  `json:"name"`
	Value   string  `json:"value"`
	Domain  string  `json:"domain"`
	Path    string  `json:"path"`
	Expires float64 `json:"expires"`
}

// browserCookies reads every cookie from the browser and keeps the ones the
// API accepts. Both storage methods return the same shape, so the older one is
// used as a fallback for builds that dropped it.
func browserCookies(ctx context.Context, conn *cdp.Conn) ([]session.Cookie, error) {
	var res struct {
		Cookies []devtoolsCookie `json:"cookies"`
	}
	err := conn.Call(ctx, "Network.getAllCookies", nil, &res)
	if err != nil {
		res.Cookies = nil
		if err2 := conn.Call(ctx, "Storage.getCookies", nil, &res); err2 != nil {
			return nil, fmt.Errorf("read browser cookies: %w", err)
		}
	}
	out := acceptCookies(res.Cookies)
	if len(out) == 0 {
		return nil, errors.New("the browser reported no mail.ru or VK cookies; sign in first")
	}
	return out, nil
}

// acceptCookies keeps the cookies the mail API accepts and drops the rest.
func acceptCookies(in []devtoolsCookie) []session.Cookie {
	out := make([]session.Cookie, 0, len(in))
	for _, c := range in {
		if c.Name == "" || !session.AcceptsDomain(c.Domain) {
			continue
		}
		out = append(out, session.Cookie{
			Name:    c.Name,
			Value:   c.Value,
			Domain:  c.Domain,
			Path:    c.Path,
			Expires: c.Expires,
		})
	}
	return out
}

package service

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	driver "github.com/SheltonZhu/115driver/pkg/driver"
)

type web115CookieCheckRoundTripper func(*http.Request) (*http.Response, error)

func (f web115CookieCheckRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func web115CookieCheckResponse(status int, contentType, body string) web115CookieCheckRoundTripper {
	return func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{contentType}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	}
}

func TestCheck115CookieOnlineSeparatesTransientFromInvalid(t *testing.T) {
	tests := []struct {
		name          string
		transport     web115CookieCheckRoundTripper
		wantErr       error
		wantTransient bool
	}{
		{name: "online", transport: web115CookieCheckResponse(200, "application/json", `{"state":true}`)},
		{name: "logged out", transport: web115CookieCheckResponse(200, "application/json", `{"state":false}`), wantErr: driver.ErrBadCookie},
		{name: "text/html json body", transport: web115CookieCheckResponse(200, "text/html", `{"state":true}`)},
		{name: "gateway error", transport: web115CookieCheckResponse(502, "text/html", `<html>bad gateway</html>`), wantTransient: true},
		{name: "risk page", transport: web115CookieCheckResponse(200, "text/html", `<html>verify</html>`), wantTransient: true},
		{name: "network error", transport: func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp: i/o timeout")
		}, wantTransient: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := driver.New()
			client.Client.SetTransport(tt.transport).SetRetryCount(0)
			err := check115CookieOnline(client)
			switch {
			case tt.wantTransient:
				if !errors.Is(err, ErrWeb115CookieCheckTransient) {
					t.Fatalf("err = %v, want transient", err)
				}
				if errors.Is(err, driver.ErrBadCookie) {
					t.Fatalf("transient failure reported as bad cookie: %v", err)
				}
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) || errors.Is(err, ErrWeb115CookieCheckTransient) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
			default:
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
			}
		})
	}
}

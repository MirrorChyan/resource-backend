package rest

import (
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/MirrorChyan/resource-backend/internal/interfaces/rest/handler"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// TestRouterConfig pins the behavior that fiber v3 changed by default and NewRouter restores.
func TestRouterConfig(t *testing.T) {
	app := NewRouter()
	app.Get("/ip", func(c fiber.Ctx) error { return c.SendString(c.IP()) })
	handler.NewMetricsHandler().Register(app)

	// a real listener, as the trusted proxy check needs a loopback peer
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() { _ = app.Shutdown() })
	base := "http://" + ln.Addr().String()

	get := func(t *testing.T, req *http.Request) (int, string) {
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(body)
	}

	t.Run("client IP is the raw X-Forwarded-For value", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, base+"/ip", nil)
		require.NoError(t, err)
		req.Header.Set(fiber.HeaderXForwardedFor, "203.0.113.7, 198.51.100.2")
		status, body := get(t, req)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, "203.0.113.7, 198.51.100.2", body)
	})

	t.Run("a GET route does not answer HEAD", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodHead, base+"/ip", nil)
		require.NoError(t, err)
		status, _ := get(t, req)
		require.Equal(t, http.StatusMethodNotAllowed, status)
	})

	t.Run("metrics are served by the net/http handler", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, base+"/metrics", nil)
		require.NoError(t, err)
		status, body := get(t, req)
		require.Equal(t, http.StatusOK, status)
		require.Contains(t, body, "go_goroutines")
	})
}

// Only a private or loopback peer is believed about the client it forwards.
func TestTrustedProxies(t *testing.T) {
	app := NewRouter()
	app.Get("/", func(c fiber.Ctx) error { return c.SendString(c.IP() + " " + c.BaseURL()) })
	h := app.Handler()
	for peer, want := range map[string]string{
		"127.0.0.1":   "203.0.113.7 https://example.com",
		"10.0.0.1":    "203.0.113.7 https://example.com",
		"172.16.0.1":  "203.0.113.7 https://example.com",
		"192.168.0.1": "203.0.113.7 https://example.com",
		"8.8.8.8":     "8.8.8.8 http://internal",
	} {
		var req fasthttp.Request
		req.SetRequestURI("/")
		req.Header.SetHost("internal")
		req.Header.Set(fiber.HeaderXForwardedFor, "203.0.113.7")
		req.Header.Set(fiber.HeaderXForwardedProto, "https")
		req.Header.Set(fiber.HeaderXForwardedHost, "example.com")
		var ctx fasthttp.RequestCtx
		ctx.Init(&req, &net.TCPAddr{IP: net.ParseIP(peer)}, nil)
		h(&ctx)
		require.Equal(t, want, string(ctx.Response.Body()), peer)
	}
}

// The log masks the cdk of every URL the router takes for an AltSource.
func TestLogURL(t *testing.T) {
	app := NewRouter()
	app.Get("/resources/:rid/altsource/:cdk", func(c fiber.Ctx) error { return c.SendString(handler.LogURL(c)) })
	h := app.Handler()
	for _, uri := range []string{
		"/resources/R/altsource/SECRET?channel=beta",
		"/resources/R/./altsource/SECRET?channel=beta",
		"/resources/R/%61ltsource/SECRET?channel=beta",
		"/Resources/R/AltSource/SECRET?channel=beta",
	} {
		var req fasthttp.Request
		req.Header.SetRequestURI(uri)
		req.Header.SetHost("internal")
		var ctx fasthttp.RequestCtx
		ctx.Init(&req, nil, nil)
		h(&ctx)
		body := string(ctx.Response.Body())
		require.Equal(t, fiber.StatusOK, ctx.Response.StatusCode(), uri)
		require.NotContains(t, body, "SECRET", uri)
		require.Contains(t, body, "***?channel=beta", uri)
	}
}

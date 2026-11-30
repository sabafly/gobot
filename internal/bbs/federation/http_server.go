/*
 * gobot -- a useful discord bot
 *
 * Copyright (C) 2024 Sabafly Developers
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package federation

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// HTTPServer serves BBS federation Origin API routes and/or Listener OAuth callback routes
// on a single shared listen address.
type HTTPServer struct {
	listenAddr string
	server     *Server
	callback   *CallbackServer
	handler    http.Handler
}

// NewHTTPServer validates listenAddr and mounts any active federation HTTP components
// (Origin Server and/or Listener CallbackServer) onto a single http.ServeMux.
func NewHTTPServer(listenAddr string, srv *Server, cb *CallbackServer) (*HTTPServer, error) {
	addr := strings.TrimSpace(listenAddr)
	if addr == "" {
		return nil, errors.New("federation http server: listen_addr is required when server or client is enabled")
	}
	hasServer := srv != nil
	hasCallback := cb != nil && cb.Enabled()
	if !hasServer && !hasCallback {
		return nil, errors.New("federation http server: at least one of server or callback server must be enabled")
	}

	mux := http.NewServeMux()
	if hasServer {
		srv.Mount(mux)
	}
	if hasCallback {
		cb.Mount(mux)
	}

	return &HTTPServer{
		listenAddr: addr,
		server:     srv,
		callback:   cb,
		handler:    withFederationSecurityHeaders(mux),
	}, nil
}

func withFederationSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// ListenAddr returns the configured TCP listen address.
func (s *HTTPServer) ListenAddr() string {
	return s.listenAddr
}

// Handler returns the combined HTTP handler (including security headers).
func (s *HTTPServer) Handler() http.Handler {
	return s.handler
}

// ListenAndServe starts the shared HTTP server and gracefully shuts down when ctx is cancelled.
func (s *HTTPServer) ListenAndServe(ctx context.Context) error {
	httpSrv := &http.Server{
		Addr:              s.listenAddr,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		attrs := []any{
			slog.String("addr", s.listenAddr),
			slog.Bool("server_enabled", s.server != nil),
			slog.Bool("callback_enabled", s.callback != nil && s.callback.Enabled()),
		}
		if s.server != nil {
			attrs = append(attrs,
				slog.String("server_base_path", s.server.basePath),
				slog.Int("peers", len(s.server.cfg.Peers)),
			)
		}
		if s.callback != nil && s.callback.Enabled() {
			attrs = append(attrs, slog.String("callback_url", s.callback.CallbackURL()))
		}
		slog.Info("BBS federation HTTP server listening", attrs...)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return nil
	}
}

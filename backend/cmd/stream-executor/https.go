package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

func serveHTTPS(ctx context.Context, address, certFile, keyFile, token string) error {
	_, port, addressErr := net.SplitHostPort(address)
	number, portErr := strconv.Atoi(port)
	if addressErr != nil || portErr != nil || number < 1 || number > 65535 {
		return errors.New("Stream executor HTTPS requires STREAM_EXECUTOR_HTTPS_ADDR as host:port")
	}
	if !filepath.IsAbs(certFile) || !filepath.IsAbs(keyFile) {
		return errors.New("Stream executor HTTPS requires absolute certificate and key file paths")
	}
	if len(token) < 32 || len(token) > 4096 || strings.IndexFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return errors.New("Stream executor HTTPS requires a token of 32 to 4096 non-whitespace characters")
	}
	certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return errors.New("cannot load Stream executor HTTPS certificate and key")
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer listener.Close()
	secured := tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}})
	return serveListener(ctx, secured, func(next http.Handler) http.Handler { return authenticatedHTTPS(token, next) })
}

func authenticatedHTTPS(token string, next http.Handler) http.Handler {
	expected := sha256.Sum256([]byte("Bearer " + token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if r.TLS == nil || r.ProtoMajor != 1 || len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.Header().Set("Connection", "close")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// The credential belongs to this transport, never to the worker protocol.
		r.Header.Del("Authorization")
		if r.Method == http.MethodGet && r.URL.Path == "/readyz" {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

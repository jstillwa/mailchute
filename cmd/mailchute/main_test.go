package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestInitLoggerSetsDefaultJSONLogger(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	var buf bytes.Buffer
	logger := initLogger(&buf)
	if slog.Default() != logger {
		t.Fatal("initLogger must install the constructed logger as slog.Default()")
	}

	slog.Info("mailchute: default logger test", "key", "val")

	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("expected valid JSON log line from slog.Default(), got %q (err=%v)", buf.String(), err)
	}
	if entry["msg"] != "mailchute: default logger test" || entry["key"] != "val" {
		t.Fatalf("unexpected default JSON log entry: %+v", entry)
	}
}

func TestGracefulHTTPDrainDecouplesRequestContextFromSignal(t *testing.T) {
	t.Run("in_flight_request_completes_after_signal_cancel", func(t *testing.T) {
		rootCtx, cancelRoot := context.WithCancel(context.Background())
		defer cancelRoot()

		reqCtx, cancelReqs := context.WithCancel(context.Background())
		defer cancelReqs()

		inHandler := make(chan struct{})
		release := make(chan struct{})
		ctxErrDuringDrain := make(chan error, 1)

		mux := http.NewServeMux()
		mux.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) {
			close(inHandler)
			<-release
			ctxErrDuringDrain <- r.Context().Err()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("drained-ok"))
		})

		srv := newHTTPServer("127.0.0.1:0", mux, reqCtx)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve(ln) }()

		type respResult struct {
			status int
			body   string
			err    error
		}
		respCh := make(chan respResult, 1)
		go func() {
			resp, err := http.Get("http://" + ln.Addr().String() + "/slow")
			if err != nil {
				respCh <- respResult{err: err}
				return
			}
			defer resp.Body.Close()
			b, rErr := io.ReadAll(resp.Body)
			respCh <- respResult{status: resp.StatusCode, body: string(b), err: rErr}
		}()

		<-inHandler

		// Simulate SIGTERM canceling rootCtx and starting HTTP drain.
		cancelRoot()
		if rootCtx.Err() == nil {
			t.Fatal("expected rootCtx to be canceled")
		}

		drainDone := make(chan struct{})
		go func() {
			drainHTTPServer(srv, cancelReqs, 2*time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
			close(drainDone)
		}()

		// Give srv.Shutdown time to start draining while the handler is still active.
		time.Sleep(40 * time.Millisecond)
		if reqCtx.Err() != nil {
			t.Fatalf("reqCtx was canceled prematurely during active drain: %v", reqCtx.Err())
		}

		close(release)

		if err := <-ctxErrDuringDrain; err != nil {
			t.Fatalf("in-flight request context was canceled before shutdown finished: %v", err)
		}
		res := <-respCh
		if res.err != nil || res.status != http.StatusOK || res.body != "drained-ok" {
			t.Fatalf("in-flight request result = %+v, want 200 drained-ok", res)
		}

		select {
		case <-drainDone:
		case <-time.After(2 * time.Second):
			t.Fatal("drainHTTPServer did not return after in-flight request completed")
		}
		if err := <-serveDone; err != nil && err != http.ErrServerClosed {
			t.Fatalf("srv.Serve err = %v", err)
		}
		if reqCtx.Err() != context.Canceled {
			t.Fatalf("expected reqCtx to be canceled after drainHTTPServer completes, got %v", reqCtx.Err())
		}
	})

	t.Run("hung_request_canceled_only_after_shutdown_timeout_expires", func(t *testing.T) {
		_, cancelRoot := context.WithCancel(context.Background())
		reqCtx, cancelReqs := context.WithCancel(context.Background())
		defer cancelReqs()

		inHandler := make(chan struct{})
		handlerCanceledAt := make(chan time.Time, 1)

		mux := http.NewServeMux()
		mux.HandleFunc("GET /hung", func(w http.ResponseWriter, r *http.Request) {
			close(inHandler)
			<-r.Context().Done()
			handlerCanceledAt <- time.Now()
		})

		srv := newHTTPServer("127.0.0.1:0", mux, reqCtx)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve(ln) }()

		clientDone := make(chan struct{})
		go func() {
			defer close(clientDone)
			resp, err := http.Get("http://" + ln.Addr().String() + "/hung")
			if err == nil {
				_ = resp.Body.Close()
			}
		}()

		<-inHandler
		cancelRoot()

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		const drainTimeout = 80 * time.Millisecond
		start := time.Now()
		drainHTTPServer(srv, cancelReqs, drainTimeout, logger)
		canceledAt := <-handlerCanceledAt

		if elapsed := canceledAt.Sub(start); elapsed < drainTimeout/2 {
			t.Fatalf("hung handler context canceled too early (%v < %v)", elapsed, drainTimeout/2)
		}
		if reqCtx.Err() != context.Canceled {
			t.Fatalf("expected reqCtx canceled after timeout expiry, got %v", reqCtx.Err())
		}
		if !bytes.Contains(logBuf.Bytes(), []byte("http shutdown error")) {
			t.Fatalf("expected shutdown warning log on timeout, got %s", logBuf.String())
		}
		<-clientDone
		_ = srv.Close()
		<-serveDone
	})
}

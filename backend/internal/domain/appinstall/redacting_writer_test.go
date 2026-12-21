package appinstall

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
)

func TestRedactingWriterImmediateOutput(t *testing.T) {
	var output bytes.Buffer
	writer := newRedactingWriter(&output, []string{"secret", "secret-key", "another-longer-secret"})
	for _, step := range []struct{ chunk, want string }{
		{"hello\n", "hello\n"},
		{"ready", "ready"},
		{" now sec", " now "},
		{"ond\n", "second\n"},
		{"token=secret", "token="},
		{"-key\n", "[redacted]\n"},
		{"secret!", "[redacted]!"},
		{"done se", "done "},
	} {
		output.Reset()
		if _, err := writer.Write([]byte(step.chunk)); err != nil {
			t.Fatal(err)
		}
		if got := output.String(); got != step.want {
			t.Fatalf("writing %q emitted %q, want %q", step.chunk, got, step.want)
		}
	}
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != "done se" {
		t.Fatalf("flush left %q", got)
	}
}

func TestRedactingWriterEveryBoundary(t *testing.T) {
	const secret = "secret-跨写入-value"
	input := "before " + secret + " and " + secret + " after"
	want := "before [redacted] and [redacted] after"
	for split := 0; split <= len(input); split++ {
		var output bytes.Buffer
		writer := newRedactingWriter(&output, []string{secret, ""})
		if n, err := writer.Write([]byte(input[:split])); err != nil || n != split {
			t.Fatalf("first write at %d returned %d, %v", split, n, err)
		}
		if _, err := writer.Write([]byte(input[split:])); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(output.String(), secret) {
			t.Fatalf("secret reached log before flush at %d", split)
		}
		if err := writer.Flush(); err != nil {
			t.Fatal(err)
		}
		if output.String() != want {
			t.Fatalf("split %d got %q, want %q", split, output.String(), want)
		}
	}
}

func TestRedactingWriterByteWritesAndReuse(t *testing.T) {
	var output bytes.Buffer
	writer := newRedactingWriter(&output, []string{"abcdef", "abc", "x", "abcdef"})
	for _, value := range []string{"prefix abcdefabcx suffix", "abcdef"} {
		for _, item := range []byte(value) {
			if _, err := writer.Write([]byte{item}); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	want := "prefi[redacted] [redacted][redacted][redacted] suffi[redacted][redacted]"
	if output.String() != want {
		t.Fatalf("got %q, want %q", output.String(), want)
	}
}

func TestRedactingWriterConcurrentWholeValues(t *testing.T) {
	var output bytes.Buffer
	writer := newRedactingWriter(&output, []string{"private"})
	var writes sync.WaitGroup
	for i := 0; i < 20; i++ {
		writes.Add(1)
		go func() {
			defer writes.Done()
			_, _ = writer.Write([]byte("private\n"))
		}()
	}
	writes.Wait()
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), strings.Repeat("[redacted]\n", 20); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

type failingRedactedOutput struct{ err error }

func (w failingRedactedOutput) Write([]byte) (int, error) { return 0, w.err }

type shortRedactedOutput struct{}

func (shortRedactedOutput) Write([]byte) (int, error) { return 0, nil }

func TestRedactingWriterOutputErrors(t *testing.T) {
	failure := errors.New("log storage failed")
	for _, test := range []struct {
		output io.Writer
		want   error
	}{{failingRedactedOutput{failure}, failure}, {shortRedactedOutput{}, io.ErrShortWrite}} {
		writer := newRedactingWriter(test.output, nil)
		if _, err := writer.Write([]byte("message")); !errors.Is(err, test.want) {
			t.Fatalf("write got %v, want %v", err, test.want)
		}
		if err := writer.Flush(); !errors.Is(err, test.want) {
			t.Fatalf("flush got %v, want %v", err, test.want)
		}
		if n, err := writer.Write([]byte("retry")); n != 0 || !errors.Is(err, test.want) {
			t.Fatalf("retry got %d, %v", n, err)
		}
	}
}

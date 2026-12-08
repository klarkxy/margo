package gitx

import (
	"errors"
	"fmt"
	"testing"
)

func TestIsTransientOutput(t *testing.T) {
	realWorld := "Cloning into 'C:\\cache\\repos\\klarkxy\\ds-dot'...\nerror: RPC failed; curl 56 OpenSSL SSL_read: SSL_ERROR_SYSCALL, errno 0\nerror: 45101 bytes of body are still expected\nfetch-pack: unexpected disconnect while reading sideband packet"
	cases := []struct {
		name   string
		output string
		want   bool
	}{
		{"real world rpc ssl", realWorld, true},
		{"curl", "error: RPC failed; curl 92 HTTP/2 stream 5 was not closed cleanly", true},
		{"early eof", "error: early EOF", true},
		{"remote hung up", "error: the remote end hung up unexpectedly", true},
		{"dns", "fatal: unable to access 'https://github.com/o/r.git/': Could not resolve host: github.com", true},
		{"connection reset", "fatal: unable to access: Connection reset by peer", true},
		{"connection timed out", "fatal: unable to access: Connection timed out", true},
		{"operation timed out", "fatal: unable to access: Operation timed out after 30000 milliseconds", true},
		{"failed connect", "fatal: unable to access: Failed to connect to github.com port 443", true},
		{"tls", "fatal: unable to access: OpenSSL TLS_read: unexpected eof", true},
		{"gnutls", "error: gnutls_handshake() failed: Error in the pull function", true},
		{"http 500", "fatal: unable to access: The requested URL returned error: 500", true},
		{"http 503", "fatal: unable to access: The requested URL returned error: 503", true},
		{"fetch pack unexpected", "fetch-pack: unexpected end of file", true},
		{"repository not found", "remote: Repository not found.", false},
		{"authentication failed", "remote: Authentication failed", false},
		{"authentication with curl", "error: RPC failed; curl 22 The requested URL returned error: 401\nfatal: Authentication failed", false},
		{"permission denied", "ERROR: Permission denied (publickey).", false},
		{"permission with curl", "error: RPC failed; curl 22 The requested URL returned error: 403\nremote: Permission denied", false},
		{"http 404", "fatal: unable to access: The requested URL returned error: 404", false},
		{"local checkout failure", "error: pathspec 'missing' did not match any file", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTransientOutput(tc.output); got != tc.want {
				t.Fatalf("IsTransientOutput() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTransientErrorUnwrapsAndMatches(t *testing.T) {
	base := errors.New("network failed")
	err := fmt.Errorf("outer: %w", &TransientError{Err: base})
	if !IsTransient(err) {
		t.Fatal("wrapped TransientError was not detected")
	}
	if !errors.Is(err, base) {
		t.Fatal("TransientError did not unwrap the original error")
	}
	if IsTransient(base) {
		t.Fatal("plain error unexpectedly transient")
	}
}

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
		{"ssl connection timeout", "fatal: unable to access 'https://github.com/liguobao/ds-harness-remote.git/': SSL connection timeout", true},
		{"connection timeout", "fatal: unable to access 'https://github.com/o/r.git/': Connection timeout", true},
		{"resolving timed out", "fatal: unable to access 'https://github.com/o/r.git/': Resolving timed out after 10000 milliseconds", true},
		{"failed connect", "fatal: unable to access: Failed to connect to github.com port 443", true},
		{"tls", "fatal: unable to access: OpenSSL TLS_read: unexpected eof", true},
		{"tls handshake", "fatal: unable to access: TLS handshake failed", true},
		{"schannel", "fatal: unable to access: schannel: failed to receive handshake", true},
		{"windows reset", "fatal: unable to access: Recv failure: Connection was reset", true},
		{"windows aborted", "fatal: unable to access: Send failure: Connection was aborted", true},
		{"ssh closed", "Connection closed by 140.82.112.4 port 22", true},
		{"broken pipe", "fatal: send-pack: broken pipe", true},
		{"network unreachable", "fatal: unable to access: Network is unreachable", true},
		{"temporary dns", "ssh: Could not resolve hostname github.com: Temporary failure in name resolution", true},
		{"http 429", "fatal: unable to access: The requested URL returned error: 429", true},
		{"gnutls", "error: gnutls_handshake() failed: Error in the pull function", true},
		{"http 500", "fatal: unable to access: The requested URL returned error: 500", true},
		{"http 503", "fatal: unable to access: The requested URL returned error: 503", true},
		{"fetch pack unexpected", "fetch-pack: unexpected end of file", true},
		{"utils not tls", "fatal: could not read from repo https://github.com/org/utils.git", false},
		{"repository not found", "remote: Repository not found.", false},
		{"authentication failed", "remote: Authentication failed", false},
		{"authentication with curl", "error: RPC failed; curl 22 The requested URL returned error: 401\nfatal: Authentication failed", false},
		{"permission denied", "ERROR: Permission denied (publickey).", false},
		{"permission with curl", "error: RPC failed; curl 22 The requested URL returned error: 403\nremote: Permission denied", false},
		{"http 400 with curl", "error: RPC failed; curl 22 The requested URL returned error: 400", false},
		{"http 404", "fatal: unable to access: The requested URL returned error: 404", false},
		{"http 410 with curl", "error: RPC failed; curl 22 The requested URL returned error: 410", false},
		{"http 422 with curl", "error: RPC failed; curl 22 The requested URL returned error: 422", false},
		{"http 451 with curl", "error: RPC failed; curl 22 The requested URL returned error: 451", false},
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

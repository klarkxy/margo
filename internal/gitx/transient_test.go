package gitx

import (
	"errors"
	"fmt"
	"testing"
)

func TestIsTransientOutput(t *testing.T) {
	realWorld := "Cloning into 'C:\\cache\\repos\\acme\\app'...\nerror: RPC failed; curl 56 OpenSSL SSL_read: SSL_ERROR_SYSCALL, errno 0\nerror: 45101 bytes of body are still expected\nfetch-pack: unexpected disconnect while reading sideband packet"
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
		{"ssl connection timeout", "fatal: unable to access 'https://github.com/acme/remote-app.git/': SSL connection timeout", true},
		{"connection timeout", "fatal: unable to access 'https://github.com/o/r.git/': Connection timeout", true},
		{"resolving timed out", "fatal: unable to access 'https://github.com/o/r.git/': Resolving timed out after 10000 milliseconds", true},
		{"connection time-out", "fatal: unable to access 'https://github.com/o/r.git/': Connection time-out", true},
		{"timeout was reached", "fatal: unable to access 'https://github.com/o/r.git/': Timeout was reached", true},
		{"operation too slow", "fatal: unable to access 'https://github.com/o/r.git/': Operation too slow. Less than 1000 bytes/sec transferred the last 60 seconds", true},
		{"ssl connect error", "fatal: unable to access 'https://github.com/o/r.git/': SSL connect error", true},
		{"tls connect error", "fatal: unable to access 'https://github.com/o/r.git/': TLS connect error: error:0A000126:SSL routines::unexpected eof while reading", true},
		{"recv failure abort", "fatal: unable to access 'https://github.com/o/r.git/': Recv failure: Software caused connection abort", true},
		{"send failure", "fatal: unable to access 'https://github.com/o/r.git/': Send failure: Broken pipe", true},
		{"empty reply from server", "fatal: unable to access 'https://github.com/o/r.git/': Empty reply from server", true},
		{"http2 stream no rpc prefix", "fatal: unable to access 'https://github.com/o/r.git/': HTTP/2 stream 1 was not closed cleanly: INTERNAL_ERROR (err 2)", true},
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
		{"ssl certificate problem", "fatal: unable to access 'https://github.com/o/r.git/': SSL certificate problem: unable to get local issuer certificate", false},
		{"ssl certificate expired", "fatal: unable to access 'https://github.com/o/r.git/': SSL certificate problem: certificate has expired", false},
		{"ssl alternative subject name", "fatal: unable to access 'https://github.com/o/r.git/': SSL: no alternative certificate subject name matches target host name 'github.com'", false},
		{"server certificate verification failed", "fatal: unable to access 'https://github.com/o/r.git/': server certificate verification failed. CAfile: /etc/ssl/certs/ca-certificates.crt", false},
		{"schannel untrusted root", "fatal: unable to access 'https://github.com/o/r.git/': schannel: SEC_E_UNTRUSTED_ROOT (0x80090325) - The certificate chain was issued by an authority that is not trusted.", false},
		{"schannel cert expired", "fatal: unable to access 'https://github.com/o/r.git/': schannel: SEC_E_CERT_EXPIRED (0x80090328) - The received certificate has expired.", false},
		{"schannel wrong principal", "fatal: unable to access 'https://github.com/o/r.git/': schannel: SEC_E_WRONG_PRINCIPAL (0x80090322) - The target principal name is incorrect.", false},
		{"schannel revoked", "fatal: unable to access 'https://github.com/o/r.git/': schannel: CRYPT_E_REVOKED (0x80092010) - The certificate or signature has been revoked.", false},
		{"x509 certificate", "fatal: unable to access 'https://github.com/o/r.git/': x509: certificate signed by unknown authority", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTransientOutput(tc.output); got != tc.want {
				t.Fatalf("IsTransientOutput() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWrapNetworkErrorDistinguishesInterruptedTransfers(t *testing.T) {
	const dropped = "error: RPC failed; curl 56 Recv failure: Connection was reset"
	for _, tc := range []struct {
		stderr      string
		transient   bool
		interrupted bool
	}{
		{dropped, true, true},
		{"error: RPC failed; curl 56 Failure when receiving data from the peer", true, true},
		{"fatal: OpenSSL SSL_connect: SSL_ERROR_SYSCALL", true, true},
		{"fatal: TLS connect error: unexpected EOF while reading", true, true},
		{"fatal: GnuTLS recv error: The TLS connection was non-properly terminated.", true, true},
		{"fatal: unable to access 'https://github.com/acme/timeout-utils.git/': Recv failure: Connection reset by peer", true, true},
		{"fatal: unable to access 'https://github.com/acme/certificate-service.git/': Recv failure: Connection reset by peer", true, true},
		{"fatal: unable to access 'https://github.com/acme/timeout-utils.git/': Operation timed out after 30000 milliseconds\n" + dropped, true, false},
		{"fatal: TLS handshake failed", true, false},
		{"error: RPC failed; curl 560", true, false},
		{"error: RPC failed; curl 28\n" + dropped, true, false},
		{"Operation too slow\n" + dropped, true, false},
		{"Connection timed out\n" + dropped, true, false},
		{"HTTP 429\n" + dropped, true, false},
		{"remote: rate limit exceeded\n" + dropped, true, false},
		{"The requested URL returned error: 503\n" + dropped, true, false},
		{"HTTP 403\n" + dropped, false, false},
		{"Authentication failed\n" + dropped, false, false},
		{"SSL certificate problem\n" + dropped, false, false},
	} {
		cause := errors.New("git fetch: " + dropped)
		err := WrapNetworkError(cause, tc.stderr)
		var transient *TransientError
		if !errors.Is(err, cause) || errors.As(err, &transient) != tc.transient ||
			(transient != nil && transient.Interrupted) != tc.interrupted {
			t.Errorf("stderr %q: got %#v, want transient=%v interrupted=%v", tc.stderr, err, tc.transient, tc.interrupted)
		}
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

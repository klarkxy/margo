package repopath

import "strings"

func Denied(p string) bool {
	p = strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	for _, seg := range strings.Split(p, "/") {
		if seg == ".git" || seg == ".ssh" || strings.HasPrefix(seg, ".env") ||
			seg == ".npmrc" || seg == ".netrc" || seg == "_netrc" ||
			seg == ".pypirc" || seg == ".dockercfg" ||
			strings.HasPrefix(seg, "id_rsa") || strings.HasPrefix(seg, "id_dsa") ||
			strings.HasPrefix(seg, "id_ecdsa") || strings.HasPrefix(seg, "id_ed25519") {
			return true
		}
		if strings.HasSuffix(seg, ".pem") || strings.HasSuffix(seg, ".key") {
			return true
		}
	}
	return false
}

func DeniedAny(paths ...string) bool {
	for _, p := range paths {
		if p != "" && Denied(p) {
			return true
		}
	}
	return false
}

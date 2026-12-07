package repopath

import "strings"

func Denied(p string) bool {
	p = strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	for _, seg := range strings.Split(p, "/") {
		if seg == ".git" || strings.HasPrefix(seg, ".env") || seg == ".npmrc" || seg == ".netrc" || strings.HasPrefix(seg, "id_rsa") {
			return true
		}
		if strings.HasSuffix(seg, ".pem") || strings.HasSuffix(seg, ".key") {
			return true
		}
	}
	return false
}

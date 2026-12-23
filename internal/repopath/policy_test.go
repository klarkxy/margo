package repopath

import "testing"

func TestDeniedSecretPaths(t *testing.T) {
	denied := []string{
		".git/config",
		"sub/.git/HEAD",
		".env",
		".env.local",
		"deploy/.ENV.production",
		".npmrc",
		"web/.npmrc",
		".netrc",
		"home/.netrc",
		"_netrc",
		`users\dev\_netrc`,
		".pypirc",
		"ci/.pypirc",
		".dockercfg",
		"docker/.dockercfg",
		".ssh/config",
		".ssh/authorized_keys",
		`home\.ssh\known_hosts`,
		"keys/.SSH/custom",
		"id_rsa",
		"keys/id_rsa.pub",
		"id_dsa",
		"keys/id_dsa.pub",
		"id_ecdsa",
		"keys/id_ecdsa_sk",
		"id_ed25519",
		"keys/ID_ED25519.pub",
		"certs/server.pem",
		"certs/PRIVATE.KEY",
	}
	for _, p := range denied {
		if !Denied(p) {
			t.Errorf("Denied(%q) = false, want true", p)
		}
	}

	allowed := []string{
		"README.md",
		"internal/repopath/policy.go",
		"docs/ssh_guide.md",
		"configs/ssh/config.yaml",
		"scripts/pypirc_template.txt",
		"scripts/netrc_helper.go",
		"scripts/dockercfg_parser.go",
		"pkg/key_manager.go",
		"pkg/pem_loader.go",
		"pkg/env_config.go",
		"pkg/git_client.go",
		"pkg/my_id_rsa.go",
		"pkg/my_id_ed25519.go",
	}
	for _, p := range allowed {
		if Denied(p) {
			t.Errorf("Denied(%q) = true, want false", p)
		}
	}
}

func TestDeniedAnyChecksBothRenameAndCopySides(t *testing.T) {
	cases := []struct {
		name string
		oldP string
		newP string
		want bool
	}{
		{"both safe", "src/a.go", "src/b.go", false},
		{"old denied ssh", ".ssh/id_ed25519", "docs/copied.txt", true},
		{"new denied pypirc", "templates/plain.ini", "home/.pypirc", true},
		{"old denied windows netrc", `cfg\_netrc`, "public/cfg.txt", true},
		{"new denied dockercfg", "docker/sample.json", "docker/.dockercfg", true},
		{"empty old safe new", "", "src/main.go", false},
		{"empty old denied new", "", "keys/id_ecdsa", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DeniedAny(tc.oldP, tc.newP); got != tc.want {
				t.Fatalf("DeniedAny(%q, %q) = %v, want %v", tc.oldP, tc.newP, got, tc.want)
			}
		})
	}
}

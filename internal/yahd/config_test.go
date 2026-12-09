package yahd

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	for _, test := range []struct {
		name, content, mirrorURL string
		invalid                  bool
	}{
		{name: "Valid", content: `mirror_url = "http://100.64.0.1:9001"
roles = ["sandbox", "privileged"]`, mirrorURL: "http://100.64.0.1:9001"},
		{name: "Hostname", content: `mirror_url = "http://yah-mirror:9001"
roles = ["sandbox", "privileged"]`, mirrorURL: "http://yah-mirror:9001"},
		{
			name:    "EmptyRoles",
			content: `mirror_url = "http://100.64.0.1:9001"`,
			invalid: true,
		},
		{name: "Credentials", content: `mirror_url = "http://user:secret@mirror:9001"
roles = ["sandbox"]`, invalid: true},
		{
			name:    "Malformed",
			content: `mirror_url =`,
			invalid: true,
		},
		{name: "ObsoleteField", content: `mirror_url = "http://mirror:9001"
roles = ["sandbox"]
go_path = "/usr/bin/go"`, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(test.content), 0600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			config, err := LoadConfig(path)
			if test.invalid {
				if !errors.Is(err, ErrConfiguration) {
					t.Errorf("LoadConfig error = %v, want ErrConfiguration", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			if config.MirrorURL != test.mirrorURL || !reflect.DeepEqual(config.Roles, []string{"sandbox", "privileged"}) {
				t.Errorf("config = %+v, want mirror URL %q and sandbox/privileged roles", config, test.mirrorURL)
			}
		})
	}
}

func TestConfiguredServiceOrder(t *testing.T) {
	config := &Config{Roles: []string{"proxy", "sandbox", "supermarket", "privileged", "mirror"}}
	if got, want := config.services(), []string{"mirror", "supermarket", "proxy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("services = %v, want %v", got, want)
	}
}

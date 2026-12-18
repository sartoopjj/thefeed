package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the actual installer functions without touching systemd or Telegram.
func TestInstallerSecretArguments(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	src, err := os.ReadFile("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("thefeed.env", "THEFEED_DOMAIN=example.invalid\nTHEFEED_KEY=test-only\nTELEGRAM_API_ID=123\nTELEGRAM_API_HASH=test-only\nTELEGRAM_PHONE=test-only\n")
	write("thefeed-server", `#!/bin/bash
[[ $THEFEED_KEY == test-only && $TELEGRAM_API_ID == 123 && $TELEGRAM_API_HASH == test-only && $TELEGRAM_PHONE == test-only ]] || exit 2
echo "$@" >> calls
touch session.json
`)
	var script strings.Builder
	for _, name := range []string{"telegram_login", "install_service", "show_config"} {
		_, rest, ok := strings.Cut(string(src), "\n"+name+"() {")
		if !ok {
			t.Fatal(name)
		}
		body, _, ok := strings.Cut(rest, "\n}")
		if !ok {
			t.Fatal(name)
		}
		script.WriteString(name + "() {" + body + "\n}\n")
	}
	script.WriteString(`
DATA_DIR=$PWD
INSTALL_DIR=$PWD
SERVICE_FILE=$PWD/unit
systemctl() { [[ $1 != is-active ]]; }
telegram_login
show_config
for mode in 0 1; do
 echo "THEFEED_NO_TELEGRAM=$mode" >> thefeed.env
 install_service
 cp unit "unit$mode"
done
`)
	cmd := exec.Command(bash, "-c", script.String())
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"calls", "unit0", "unit1", "../../docker-compose.yml", "../../Makefile"} {
		path := name
		if !strings.HasPrefix(name, "..") {
			path = filepath.Join(dir, name)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		for _, arg := range []string{"--key ", "--api-id ", "--api-hash ", "--phone ", "test-only", "sudo env "} {
			if strings.Contains(s, arg) {
				t.Errorf("%s exposes a credential argument", name)
			}
		}
		if name == "calls" && (!strings.Contains(s, "--login-only") || !strings.Contains(s, "--print-config")) {
			t.Fatal("missing helper invocation")
		}
		if strings.HasPrefix(name, "unit") && (!strings.Contains(s, "EnvironmentFile="+dir+"/thefeed.env") || strings.Contains(s, "--no-telegram") != (name == "unit1")) {
			t.Errorf("%s: wrong service settings", name)
		}
	}
}

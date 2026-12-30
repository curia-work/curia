package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPluginListAndInfoDisplayWidgets(t *testing.T) {
	home := t.TempDir()
	pluginsDir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
read line
printf '{"v":1,"id":"1","ok":true,"result":{"name":"host-probe","version":"1.1.0","protocol":"curia.plugin.stdio.v1","description":"Probe remote hosts","hooks":[],"commands":[{"name":"check","summary":"Check hosts","cli_mode":"passthrough"}],"widgets":[{"id":"remote-hosts","title":"Remote Hosts","slots":["sidebar","statusbar"],"command":"check","args":["--widget-json"],"refresh_seconds":60,"timeout_ms":10000}],"permissions":["network"]}}\n'
`
	if err := os.WriteFile(filepath.Join(pluginsDir, "host-probe"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	bin := buildTestBinary(t)
	env := []string{
		"HOME=" + home,
		"CURIA_HOME=" + home,
		"CURIA_LANG=en",
		"PATH=" + os.Getenv("PATH"),
	}

	listOutZh, err := runCuriaZeroPy(t, bin, env, "plugin", "list")
	if err != nil {
		t.Fatalf("curia plugin list (zh) failed: %v\nout=%s", err, listOutZh)
	}
	if !strings.Contains(listOutZh, "remote-hosts [sidebar, statusbar]") {
		t.Fatalf("curia plugin list (zh) missing widget line:\n%s", listOutZh)
	}

	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"language":"en"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	listOutEn, err := runCuriaZeroPy(t, bin, env, "plugin", "list")
	if err != nil {
		t.Fatalf("curia plugin list (en) failed: %v\nout=%s", err, listOutEn)
	}
	if !strings.Contains(listOutEn, "widgets: remote-hosts [sidebar, statusbar]") {
		t.Fatalf("curia plugin list (en) missing widget line:\n%s", listOutEn)
	}

	infoOut, err := runCuriaZeroPy(t, bin, env, "plugin", "info", "host-probe")
	if err != nil {
		t.Fatalf("curia plugin info failed: %v\nout=%s", err, infoOut)
	}
	if !strings.Contains(infoOut, `"remote-hosts"`) || !strings.Contains(infoOut, `"statusbar"`) {
		t.Fatalf("curia plugin info missing widget metadata:\n%s", infoOut)
	}
}

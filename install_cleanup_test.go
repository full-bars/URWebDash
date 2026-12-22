package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestInstallerCleansStagingBeforeSetup(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	staging := filepath.Join(root, "staging")
	for _, p := range []string{bin, staging} {
		if err := os.Mkdir(p, 0755); err != nil {
			t.Fatal(err)
		}
	}
	scripts := map[string]string{
		"curl": "#!/bin/sh\nexit 0\n",
		"tar":  "#!/bin/sh\nwhile [ \"$1\" != -C ]; do shift; done\nprintf '#!/bin/sh\\n[ -z \\\"$(ls -A \\\"$TMPDIR\\\")\\\" ]\\n' > \"$2/urwebdash\"\n",
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "install.sh")
	cmd.Env = append(os.Environ(), "HOME="+root, "TMPDIR="+staging, "INSTALL_DIR="+filepath.Join(root, "installed"), "PATH="+bin+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
}

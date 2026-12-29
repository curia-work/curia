package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadPersonalHandbookRejectsSymlinksAndNonRegularFiles(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()

	// Create secret files both inside $CURIA_HOME/secrets and outside $CURIA_HOME.
	if err := os.MkdirAll(filepath.Join(home, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	inSecret := filepath.Join(home, "secrets", "key.env")
	if err := os.WriteFile(inSecret, []byte("SECRET_TOKEN=top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outSecret := filepath.Join(outside, "etc-shadow.txt")
	if err := os.WriteFile(outSecret, []byte("OUTSIDE_SECRET=12345\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	benign := filepath.Join(home, "other.md")
	if err := os.WriteFile(benign, []byte("Benign content\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hbPath := PersonalHandbookPath(home)

	// 1. Symlink to ./secrets/key.env MUST be rejected.
	if err := os.Symlink("./secrets/key.env", hbPath); err != nil {
		t.Fatal(err)
	}
	if body, ok := ReadPersonalHandbook(home); ok || body != "" {
		t.Fatalf("expected symlink handbook.md -> ./secrets/key.env to be rejected, got ok=%v body=%q", ok, body)
	}
	if sec := FormatPersonalHandbookSection(home, Load(home)); sec != "" {
		t.Fatalf("expected empty prompt section for symlinked handbook.md, got %q", sec)
	}
	_ = os.Remove(hbPath)

	// 2. Symlink outside $CURIA_HOME MUST be rejected.
	if err := os.Symlink(outSecret, hbPath); err != nil {
		t.Fatal(err)
	}
	if body, ok := ReadPersonalHandbook(home); ok || body != "" {
		t.Fatalf("expected symlink handbook.md -> outside file to be rejected, got ok=%v body=%q", ok, body)
	}
	_ = os.Remove(hbPath)

	// 3. Even symlink to another file inside $CURIA_HOME MUST be rejected.
	if err := os.Symlink(benign, hbPath); err != nil {
		t.Fatal(err)
	}
	if body, ok := ReadPersonalHandbook(home); ok || body != "" {
		t.Fatalf("expected symlink handbook.md -> other.md to be rejected, got ok=%v body=%q", ok, body)
	}
	_ = os.Remove(hbPath)

	// 4. Directory named handbook.md MUST be rejected.
	if err := os.Mkdir(hbPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if body, ok := ReadPersonalHandbook(home); ok || body != "" {
		t.Fatalf("expected directory handbook.md to be rejected, got ok=%v body=%q", ok, body)
	}
	_ = os.Remove(hbPath)

	// 5. Regular file handbook.md succeeds normally.
	if err := os.WriteFile(hbPath, []byte("  # Personal Rules\nAlways test.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	body, ok := ReadPersonalHandbook(home)
	if !ok || body != "# Personal Rules\nAlways test." {
		t.Fatalf("expected regular handbook.md to load cleanly, got ok=%v body=%q", ok, body)
	}
}

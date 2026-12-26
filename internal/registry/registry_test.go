package registry

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestRegistryPreserveFieldsAndConcurrentUpdate(t *testing.T) {
	home := t.TempDir()
	seed := `{
  "focus": "w1",
  "custom_top": 42,
  "workers": {
    "w1": {
      "status": "STARTING",
      "window": "@1",
      "extra_field": "preserve-me"
    }
  }
}`
	if err := os.WriteFile(filepath.Join(home, "registry.json"), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	st := New(home)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			err := st.Update(func(reg *Registry) error {
				reg.Workers["w1"]["status"] = "PROGRESS"
				reg.Workers["w1"]["last_summary"] = "ok"
				return nil
			})
			if err != nil {
				t.Errorf("concurrent update %d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	reg, err := st.Read()
	if err != nil {
		t.Fatal(err)
	}
	if reg.Focus != "w1" {
		t.Fatalf("focus=%q, want w1", reg.Focus)
	}
	if reg.Workers["w1"].String("extra_field") != "preserve-me" {
		t.Fatalf("extra_field lost: %+v", reg.Workers["w1"])
	}
	if reg.Extra["custom_top"] != float64(42) {
		t.Fatalf("custom_top lost: %+v", reg.Extra)
	}
}

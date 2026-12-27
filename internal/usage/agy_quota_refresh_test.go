package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseAgyUsageJSON_StructuredAndTSV(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	structured := []byte(`{
		"command": {
			"data": {
				"groups": [
					{
						"name": "Gemini",
						"buckets": [
							{
								"id": "gemini-5h",
								"window": "5h",
								"name": "Five hour limit",
								"remaining_fraction": 0.725,
								"reset_time": "2026-12-27T14:00:00Z"
							},
							{
								"id": "gemini-weekly",
								"window": "weekly",
								"name": "Weekly limit",
								"remaining_fraction": 0.40,
								"reset_time": "2027-01-03T00:00:00Z"
							}
						]
					}
				]
			}
		}
	}`)

	doc, err := ParseAgyUsageJSON(structured, now)
	if err != nil {
		t.Fatalf("ParseAgyUsageJSON structured failed: %v", err)
	}
	if doc["engine"] != "agy" {
		t.Fatalf("expected engine=agy, got %v", doc["engine"])
	}
	if doc["updated_at"] != "2026-12-27T10:00:00Z" || doc["fetched_at"] != "2026-12-27T10:00:00Z" {
		t.Fatalf("unexpected timestamps: updated_at=%v fetched_at=%v", doc["updated_at"], doc["fetched_at"])
	}
	buckets, ok := doc["buckets"].([]map[string]any)
	if !ok || len(buckets) != 2 {
		t.Fatalf("expected 2 structured buckets, got %#v", doc["buckets"])
	}
	if buckets[0]["id"] != "gemini-5h" || buckets[0]["remaining_fraction"] != 0.725 {
		t.Fatalf("unexpected first bucket: %#v", buckets[0])
	}

	// TSV fallback when command.data.groups is absent
	tsvPayload := []byte(`{
		"response": "Gemini\tFive hour limit\t65%\t2026-12-27T15:00:00Z\nGemini\tWeekly limit\t80%\t2027-01-03T00:00:00Z\nClaude/GPT\tFive hour limit\t50%\t2026-12-27T15:00:00Z\n"
	}`)
	docTSV, err := ParseAgyUsageJSON(tsvPayload, now)
	if err != nil {
		t.Fatalf("ParseAgyUsageJSON TSV fallback failed: %v", err)
	}
	tsvBuckets, ok := docTSV["buckets"].([]map[string]any)
	if !ok || len(tsvBuckets) != 3 {
		t.Fatalf("expected 3 TSV buckets, got %#v", docTSV["buckets"])
	}
	if tsvBuckets[0]["id"] != "gemini-5h" || tsvBuckets[1]["id"] != "gemini-weekly" || tsvBuckets[2]["id"] != "3p-5h" {
		t.Fatalf("unexpected TSV bucket IDs: %#v", tsvBuckets)
	}
}

func TestReadAgyQuota_StaleDetectionAndExpiredReset(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	writeQuota := func(t *testing.T, payload map[string]any) string {
		t.Helper()
		dir := t.TempDir()
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "agy-quota.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	// 1. Fresh fetched_at (RFC3339) with future reset_time -> not stale
	homeFresh := writeQuota(t, map[string]any{
		"fetched_at": now.Add(-2 * time.Minute).Format(time.RFC3339),
		"buckets": []map[string]any{
			{"id": "gemini-5h", "remaining_fraction": 0.8, "reset_time": now.Add(2 * time.Hour).Format(time.RFC3339)},
			{"id": "gemini-weekly", "remaining_fraction": 0.6, "reset_time": now.Add(72 * time.Hour).Format(time.RFC3339)},
		},
	})
	pq := ReadAgyQuota(homeFresh, "", now, 15*time.Minute)
	if pq == nil {
		t.Fatalf("expected non-nil quota")
	}
	if pq.Stale {
		t.Fatalf("expected fresh quota not to be stale")
	}
	if len(pq.Buckets) != 2 {
		t.Fatalf("expected 2 buckets, got %d", len(pq.Buckets))
	}

	// 2. Missing timestamp -> stale when maxAge > 0
	homeNoTS := writeQuota(t, map[string]any{
		"buckets": []map[string]any{
			{"id": "gemini-5h", "remaining_fraction": 0.8, "reset_time": now.Add(2 * time.Hour).Format(time.RFC3339)},
		},
	})
	pqNoTS := ReadAgyQuota(homeNoTS, "", now, 15*time.Minute)
	if pqNoTS == nil || !pqNoTS.Stale {
		t.Fatalf("expected quota without timestamp to be marked stale, got %#v", pqNoTS)
	}

	// 3. Recent fetched_at, but bucket reset_time is already in the past -> stale
	homeExpiredReset := writeQuota(t, map[string]any{
		"fetched_at": now.Add(-1 * time.Minute).Format(time.RFC3339),
		"buckets": []map[string]any{
			{"id": "gemini-5h", "remaining_fraction": 0.1, "reset_time": now.Add(-5 * time.Minute).Format(time.RFC3339)},
		},
	})
	pqExp := ReadAgyQuota(homeExpiredReset, "", now, 15*time.Minute)
	if pqExp == nil || !pqExp.Stale {
		t.Fatalf("expected quota with expired reset_time to be marked stale, got %#v", pqExp)
	}
}

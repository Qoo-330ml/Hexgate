package main

import (
	"encoding/json"
	"testing"
)

func TestPanSou_FlexibleNumericDatetimeAndPasswordDecode(t *testing.T) {
	raw := []byte(`{
		"code": 0,
		"data": {
			"merged_by_type": {
				"115": [
					{
						"url": "https://115cdn.com/s/sw3abc123",
						"password": 1234,
						"note": "测试电影 2026 4K",
						"datetime": 1734652800,
						"source": "tg",
						"size": "123456789"
					}
				]
			}
		}
	}`)
	var env panSouEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("json.Unmarshal failed on numeric password/datetime: %v", err)
	}
	if env.Data == nil || len(env.Data.MergedByType["115"]) != 1 {
		t.Fatalf("expected 1 merged 115 item, got %+v", env.Data)
	}
	rec := env.Data.MergedByType["115"][0].toRecord("115")
	if rec.Password != "1234" {
		t.Fatalf("password = %q, want \"1234\"", rec.Password)
	}
	if rec.Datetime != "1734652800" {
		t.Fatalf("datetime = %q, want \"1734652800\"", rec.Datetime)
	}
	if rec.SizeBytes != 123456789 {
		t.Fatalf("size = %d, want 123456789", rec.SizeBytes)
	}
	items, err := parsePanSouPayload(raw, []string{"115"})
	if err != nil || len(items) != 1 || items[0].ReceiveCode != "1234" {
		t.Fatalf("parsePanSouPayload = (%+v, %v), want 1 item with ReceiveCode 1234", items, err)
	}
}

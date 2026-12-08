package driver115

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
)

func TestSnapIDsForMIDParsesNestedMessagePayload(t *testing.T) {
	history := map[string]any{
		"data": []any{
			map[string]any{"mid": "old", "message": `{"file":[{"snap_id":"skip"}]}`},
			map[string]any{"mid": "123", "message": `{"file":[{"snap_id":"a"},{"snap_ids":"b,c"}]}`},
		},
	}
	got := snapIDsForMID(history, "123")
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("snap ids = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("snap ids = %#v, want %#v", got, want)
		}
	}
}

func TestChatFileEntryUses115FileFields(t *testing.T) {
	entry := chatFileEntry(models.File{
		Name:     "movie.mkv",
		CID:      "100",
		Size:     123,
		PickCode: "pc",
		Sha1:     "ABC",
	})
	if entry["pickcode"] != "pc" || entry["pid"] != "100" || entry["sha1"] != "ABC" {
		t.Fatalf("entry = %#v", entry)
	}
	if entry["t"] != "mkv" || entry["folder"] != 0 {
		t.Fatalf("entry = %#v", entry)
	}
}

func TestNormalizeChatContactIDRemovesCookieSuffix(t *testing.T) {
	if got := normalizeChatContactID("1182480_M1_1781016007"); got != "1182480" {
		t.Fatalf("contact id = %q", got)
	}
}

func TestChatHistoryItemsSelectsContactList(t *testing.T) {
	resp := map[string]any{
		"data": map[string]any{
			"101": map[string]any{
				"list": []any{map[string]any{"mid": "123"}},
			},
		},
	}
	items := chatHistoryItems(resp, "101")
	if len(items) != 1 || firstDeepString(items[0], "mid") != "123" {
		t.Fatalf("items = %#v", items)
	}
}

func TestChatSendLimitReachedMatchesNested115Response(t *testing.T) {
	resp := map[string]any{
		"code":    float64(43400012),
		"message": "文件预检查失败(code:0): 抱歉，你发送的次数已达上限，请明天再试",
		"data": map[string]any{
			"contacts_map": map[string]any{
				"1182480": []any{
					map[string]any{"code": float64(43400012), "message": "抱歉，你发送的次数已达上限，请明天再试"},
				},
			},
		},
	}
	if !chatSendLimitReached(resp) {
		t.Fatalf("chatSendLimitReached = false")
	}
	err := fmt.Errorf("%w: %s", ErrChatSendLimitReached, compactJSON(resp))
	if !errors.Is(err, ErrChatSendLimitReached) {
		t.Fatalf("errors.Is did not match ErrChatSendLimitReached")
	}
}

func TestChatReceiveFormAddsPartFolderIDs(t *testing.T) {
	form, err := chatReceiveForm("4577361", "mid1", []string{"topSnap"}, "targetDir", &ChatReceiveParts{
		FolderIDs: map[string][]string{"topSnap": {"2980104454013682956"}},
	})
	if err != nil {
		t.Fatalf("chatReceiveForm: %v", err)
	}
	if form.Get("contact_id") != "4577361" || form.Get("mid") != "mid1" || form.Get("snap_ids") != "topSnap" {
		t.Fatalf("form = %#v", form)
	}
	if form.Get("target") != "U_1_targetDir" {
		t.Fatalf("target = %q", form.Get("target"))
	}
	want := `{"topSnap":["2980104454013682956"]}`
	if form.Get("part_folder_ids") != want {
		t.Fatalf("part_folder_ids = %q, want %q", form.Get("part_folder_ids"), want)
	}
}

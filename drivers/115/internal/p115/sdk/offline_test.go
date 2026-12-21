package sdk

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAddOfflineTaskURIsSingleAndErrorCodes(t *testing.T) {
	origSpace := offlineSpaceEndpoint
	origSingle := offlineAddSingleEndpoint
	origBatch := offlineAddBatchEndpoint
	defer func() {
		offlineSpaceEndpoint = origSpace
		offlineAddSingleEndpoint = origSingle
		offlineAddBatchEndpoint = origBatch
	}()

	var gotReferer, gotURL, gotWP, gotUID, gotSign, gotTime string
	mode := "ok"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json;charset=UTF-8")
		switch r.URL.Path {
		case "/space":
			if r.Header.Get("Referer") != "https://115.com/" {
				t.Errorf("space Referer = %q, want https://115.com/", r.Header.Get("Referer"))
			}
			_, _ = w.Write([]byte(`{"state":true,"sign":"deadbeef1234567890abcdef12345678","time":1797402311}`))
		case "/add_single":
			_ = r.ParseForm()
			gotReferer = r.Header.Get("Referer")
			gotURL = r.FormValue("url")
			gotWP = r.FormValue("wp_path_id")
			gotUID = r.FormValue("uid")
			gotSign = r.FormValue("sign")
			gotTime = r.FormValue("time")
			switch mode {
			case "ok":
				_, _ = w.Write([]byte(`{"state":true,"errno":0,"errcode":0,"info_hash":"0123456789abcdef0123456789abcdef01234567","name":"demo"}`))
			case "invalid":
				_, _ = w.Write([]byte(`{"state":false,"errno":0,"errcode":10004,"errtype":"err","error_msg":"错误的链接"}`))
			case "existed":
				_, _ = w.Write([]byte(`{"state":false,"errno":0,"errcode":10008,"error_msg":"任务已经存在","info_hash":"0123456789abcdef0123456789abcdef01234567"}`))
			case "existed_no_errcode":
				_, _ = w.Write([]byte(`{"state":false,"error_msg":"任务已存在，请勿输入重复的链接地址","errno":0,"errtype":""}`))
			case "existed_unicode":
				_, _ = w.Write([]byte(`{"state":false,"error_msg":"\u4efb\u52a1\u5df2\u5b58\u5728\uff0c\u8bf7\u52ff\u8f93\u5165\u91cd\u590d\u7684\u94fe\u63a5\u5730\u5740","errno":0,"errtype":""}`))
			case "quota":
				_, _ = w.Write([]byte(`{"state":false,"errno":0,"errcode":10010,"error_msg":"配额不足"}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	offlineSpaceEndpoint = srv.URL + "/space"
	offlineAddSingleEndpoint = srv.URL + "/add_single"

	cli := Default()
	cli.UserID = 123456

	magnet := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=test"
	hashes, err := cli.AddOfflineTaskURIs([]string{magnet}, "")
	if err != nil {
		t.Fatalf("AddOfflineTaskURIs single ok: %v", err)
	}
	if len(hashes) != 1 || hashes[0] != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("unexpected hashes: %v", hashes)
	}
	if gotReferer != "https://115.com/" || gotURL != magnet || gotWP != "0" || gotUID != "123456" || gotSign != "deadbeef1234567890abcdef12345678" || gotTime != "1797402311" {
		t.Fatalf("unexpected form fields: ref=%q url=%q wp=%q uid=%q sign=%q time=%q", gotReferer, gotURL, gotWP, gotUID, gotSign, gotTime)
	}

	mode = "invalid"
	if _, err := cli.AddOfflineTaskURIs([]string{"bad-link"}, "999"); !errors.Is(err, ErrOfflineInvalidLink) {
		t.Fatalf("expected ErrOfflineInvalidLink for errcode 10004, got %v", err)
	}

	mode = "existed"
	existedHashes, err := cli.AddOfflineTaskURIs([]string{magnet}, "999")
	if !errors.Is(err, ErrOfflineTaskExisted) {
		t.Fatalf("expected ErrOfflineTaskExisted for errcode 10008, got %v", err)
	}
	if len(existedHashes) != 1 || existedHashes[0] != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("expected info_hash preserved on 10008, got %v", existedHashes)
	}

	mode = "existed_no_errcode"
	if _, err := cli.AddOfflineTaskURIs([]string{magnet}, "999"); !errors.Is(err, ErrOfflineTaskExisted) {
		t.Fatalf("expected ErrOfflineTaskExisted for errno=0 任务已存在, got %v", err)
	}

	mode = "existed_unicode"
	if _, err := cli.AddOfflineTaskURIs([]string{magnet}, "999"); !errors.Is(err, ErrOfflineTaskExisted) {
		t.Fatalf("expected ErrOfflineTaskExisted for unicode-escaped 任务已存在, got %v", err)
	}

	mode = "quota"
	if _, err := cli.AddOfflineTaskURIs([]string{magnet}, "999"); !errors.Is(err, ErrOfflineNoTimes) {
		t.Fatalf("expected ErrOfflineNoTimes for errcode 10010, got %v", err)
	}
}

func TestAddOfflineTaskURIsBatchAndPerItemError(t *testing.T) {
	origSpace := offlineSpaceEndpoint
	origBatch := offlineAddBatchEndpoint
	defer func() {
		offlineSpaceEndpoint = origSpace
		offlineAddBatchEndpoint = origBatch
	}()

	var gotURL0, gotURL1, gotWP string
	mode := "ok"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json;charset=UTF-8")
		switch r.URL.Path {
		case "/space":
			_, _ = w.Write([]byte(`{"state":true,"sign":"abc123","time":"1797402311"}`))
		case "/add_batch":
			_ = r.ParseForm()
			gotURL0 = r.FormValue("url[0]")
			gotURL1 = r.FormValue("url[1]")
			gotWP = r.FormValue("wp_path_id")
			if mode == "ok" {
				_, _ = w.Write([]byte(`{"state":true,"errno":0,"errcode":0,"result":[{"state":true,"info_hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},{"state":true,"info_hash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]}`))
			} else {
				// 115 returns outer state=true even when individual items fail with errcode=10004.
				_, _ = w.Write([]byte(`{"state":true,"errno":0,"errcode":0,"result":[{"state":false,"errno":0,"errcode":10004,"error_msg":"错误的链接"},{"state":false,"errno":0,"errcode":10004,"error_msg":"错误的链接"}]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	offlineSpaceEndpoint = srv.URL + "/space"
	offlineAddBatchEndpoint = srv.URL + "/add_batch"

	cli := Default()
	cli.UserID = 777

	u0 := "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	u1 := "magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	hashes, err := cli.AddOfflineTaskURIs([]string{u0, u1}, "3583137685591558131")
	if err != nil {
		t.Fatalf("batch ok failed: %v", err)
	}
	if len(hashes) != 2 || hashes[0] != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || hashes[1] != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
		t.Fatalf("unexpected batch hashes: %v", hashes)
	}
	if gotURL0 != u0 || gotURL1 != u1 || gotWP != "3583137685591558131" {
		t.Fatalf("unexpected batch params: u0=%q u1=%q wp=%q", gotURL0, gotURL1, gotWP)
	}

	mode = "item_fail"
	if _, err := cli.AddOfflineTaskURIs([]string{"bad0", "bad1"}, "0"); !errors.Is(err, ErrOfflineInvalidLink) {
		t.Fatalf("expected ErrOfflineInvalidLink when batch items fail under outer state=true, got %v", err)
	}
}

func TestAddOfflineTaskURIsRespectsContextCancel(t *testing.T) {
	origSpace := offlineSpaceEndpoint
	defer func() { offlineSpaceEndpoint = origSpace }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":true,"sign":"abc123","time":1797402311}`))
	}))
	defer srv.Close()

	offlineSpaceEndpoint = srv.URL + "/space"
	cli := Default()
	cli.UserID = 123

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := cli.AddOfflineTaskURIsContext(ctx, []string{"magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, "0"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestGetErrSummarizesVerboseJSONAndHTML(t *testing.T) {
	longED2K := strings.Repeat(`ed2k://|file|石纪元.Dr.Stone.2019.S01E01.2160p.BDRip.mkv|1117657599|50F8F536571EEB7D6DBA38B68B68B2F6|/\n`, 40)
	jsonBody := `{"state":false,"error_msg":"错误的链接","errno":0,"errtype":"err","errcode":10004,"url":"` + longED2K + `"}`

	err := GetErr(10004, jsonBody)
	if !errors.Is(err, ErrOfflineInvalidLink) {
		t.Fatalf("expected ErrOfflineInvalidLink, got %v", err)
	}
	msg := err.Error()
	if strings.Contains(msg, "ed2k://") || strings.Contains(msg, `"url"`) {
		t.Fatalf("expected echoed url stripped from error message, got %q", msg)
	}
	if !strings.Contains(msg, "错误的链接") {
		t.Fatalf("expected readable error_msg preserved, got %q", msg)
	}

	unknownErr := GetErr(99999, `{"state":false,"errcode":99999,"error_msg":"服务端临时异常","url":"`+longED2K+`"}`)
	if !errors.Is(unknownErr, ErrUnexpected) {
		t.Fatalf("expected ErrUnexpected, got %v", unknownErr)
	}
	if strings.Contains(unknownErr.Error(), "ed2k://") || !strings.Contains(unknownErr.Error(), "服务端临时异常") {
		t.Fatalf("unexpected summarized unknown error: %q", unknownErr.Error())
	}

	htmlErr := GetErr(502, `<!DOCTYPE html><html><head><title>502 Bad Gateway</title></head><body><h1>Bad Gateway</h1></body></html>`)
	if strings.Contains(htmlErr.Error(), "<html") || !strings.Contains(htmlErr.Error(), "502 Bad Gateway") {
		t.Fatalf("expected HTML title summary without raw tags, got %q", htmlErr.Error())
	}
}

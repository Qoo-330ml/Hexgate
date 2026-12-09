package sdk

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGetFilesReturnsErrDirNotFoundOnCategoryMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/files":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"state":true,"cid":0,"count":1,"data":[{"fid":"1","cid":"0","n":"root-file"}]}`))
		case "/behavior/detail":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"state":true,"data":{"list":[{"id":101,"type":14,"file_id":"999","parent_id":"10","file_name":"Movie.mkv","pick_code":"abc123","sha1":"deadbeef","update_time":1700000000}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New()
	_, err := GetFiles(c.NewRequest(), "123456", WithApiURL(srv.URL+"/files"))
	if !errors.Is(err, ErrDirNotFound) {
		t.Fatalf("GetFiles() err = %v, want ErrDirNotFound", err)
	}
}

func TestGetBehaviorDetailParsesList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":true,"data":{"list":[{"id":"202","type":14,"file_id":998,"parent_id":"12","file_name":"Show.S01E01.mkv","pick_code":"pk998","sha1":"abc","update_time":"1700000001"}]}}`))
	}))
	defer srv.Close()

	c := New()
	c.Client.SetBaseURL(srv.URL)
	// Override request URL via transport rewrite for test isolation
	c.Client.SetTransport(&rewriteHostTransport{target: srv.URL, base: http.DefaultTransport})

	resp, err := c.GetBehaviorDetail(0, 50)
	if err != nil {
		t.Fatalf("GetBehaviorDetail() error = %v", err)
	}
	if len(resp.List) != 1 {
		t.Fatalf("len(List) = %d, want 1", len(resp.List))
	}
	ev := resp.List[0]
	if ev.ID != 202 || ev.Type != 14 || ev.FileID != "998" || ev.PickCode != "pk998" {
		t.Fatalf("unexpected behavior event: %+v", ev)
	}
}

type rewriteHostTransport struct {
	target string
	base   http.RoundTripper
}

func (t *rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = "http"
	clone.URL.Host = t.target[len("http://"):]
	return t.base.RoundTrip(clone)
}

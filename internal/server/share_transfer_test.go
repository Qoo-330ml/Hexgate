package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/gin-gonic/gin"
)

func TestReadShareTransferRequestPreservesMediaIdentityFromJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{
		"link":"https://115.com/s/test",
		"tmdb_id":106449,
		"media_type":"tv",
		"season_number":1,
		"subscription_id":27,
		"media_request_id":8,
		"canonical_title":"凡人修仙传",
		"original_title":"A Record of a Mortal's Journey to Immortality",
		"year":2020,
		"start_episode_number":1,
		"total_episode_count":26
	}`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/api/share-transfer", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	req, err := readShareTransferRequest(c)
	if err != nil {
		t.Fatal(err)
	}
	if req.TMDBID != 106449 || req.MediaType != "tv" || req.MediaRequestID != 8 || req.CanonicalTitle != "凡人修仙传" || req.Year != 2020 || req.SeasonNumber == nil || *req.SeasonNumber != 1 || req.StartEpisodeNumber != 1 || req.TotalEpisodeCount != 26 {
		t.Fatalf("media identity was dropped: %+v", req)
	}
}

func TestReadShareTransferRequestPreservesMediaIdentityFromQueryAndForm(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name        string
		method      string
		target      string
		contentType string
		body        string
	}{
		{
			name:   "query",
			method: http.MethodGet,
			target: "/api/share-transfer?link=https%3A%2F%2F115.com%2Fs%2Ftest&tmdb_id=20&media_type=movie&canonical_title=Test&year=2024&subscription_id=9",
		},
		{
			name:        "form",
			method:      http.MethodPost,
			target:      "/api/share-transfer",
			contentType: "application/x-www-form-urlencoded",
			body:        "link=https%3A%2F%2F115.com%2Fs%2Ftest&tmdb_id=20&media_type=movie&canonical_title=Test&year=2024&subscription_id=9",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(tt.method, tt.target, bytes.NewBufferString(tt.body))
			if tt.contentType != "" {
				c.Request.Header.Set("Content-Type", tt.contentType)
			}
			req, err := readShareTransferRequest(c)
			if err != nil {
				t.Fatal(err)
			}
			if req.TMDBID != 20 || req.MediaType != "movie" || req.CanonicalTitle != "Test" || req.Year != 2024 {
				t.Fatalf("media identity was dropped: %+v", req)
			}
		})
	}
}

func TestBuildMediaPipelineJobRejectsPartialIdentity(t *testing.T) {
	_, err := buildMediaPipelineJob(shareTransferRequest{TMDBID: 106449}, 2, nil, true, false)
	if err == nil {
		t.Fatal("partial media identity was accepted")
	}
}

func TestParse115ShareLink(t *testing.T) {
	tests := []struct {
		name        string
		link        string
		shareCode   string
		receiveCode string
	}{
		{
			name:        "115 link with password",
			link:        "https://115.com/s/swabc123?password=w816",
			shareCode:   "swabc123",
			receiveCode: "w816",
		},
		{
			name:        "115cdn link with pwd",
			link:        "https://115cdn.com/s/swabc123?pwd=w816",
			shareCode:   "swabc123",
			receiveCode: "w816",
		},
		{
			name:        "scheme omitted",
			link:        "115.com/s/swabc123?receive_code=w816",
			shareCode:   "swabc123",
			receiveCode: "w816",
		},
		{
			name:        "115 link with access code in fragment",
			link:        "https://115.com/s/swabc123#1111",
			shareCode:   "swabc123",
			receiveCode: "1111",
		},
		{
			name:        "telegram message with labeled access code",
			link:        "海豹突击队.全3季.1080P.中文字幕.收藏版.268.86GB【美剧】\nhttps://115.com/s/sw3rj9w33cg#\n访问码：1111",
			shareCode:   "sw3rj9w33cg",
			receiveCode: "1111",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shareCode, receiveCode, err := parse115ShareLink(tt.link)
			if err != nil {
				t.Fatalf("parse115ShareLink returned error: %v", err)
			}
			if shareCode != tt.shareCode || receiveCode != tt.receiveCode {
				t.Fatalf("got (%s, %s), want (%s, %s)", shareCode, receiveCode, tt.shareCode, tt.receiveCode)
			}
		})
	}
}

func TestFindOrganizerTaskBySourcePath(t *testing.T) {
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{
			Tasks: []gcfg.OrganizerTask{
				{Name: "A", SourcePath: "video/待整理"},
				{Name: "B", SourcePath: "/video/另一组/"},
			},
		},
	}

	idx, task, err := findOrganizerTaskBySourcePath(cfg, "video/另一组")
	if err != nil {
		t.Fatalf("findOrganizerTaskBySourcePath returned error: %v", err)
	}
	if idx != 1 || task.Name != "B" {
		t.Fatalf("got index=%d task=%s, want index=1 task=B", idx, task.Name)
	}
}

func TestShareFileSupportsFileIDAlias(t *testing.T) {
	var file sdkdriver.ShareFile
	if err := json.Unmarshal([]byte(`{"file_id":"12345","n":"movie.mkv"}`), &file); err != nil {
		t.Fatalf("unmarshal share file: %v", err)
	}
	if file.FileIDAlt != "12345" {
		t.Fatalf("FileIDAlt=%q, want 12345", file.FileIDAlt)
	}
}

func TestShareFileSupportsNumericID(t *testing.T) {
	var file sdkdriver.ShareFile
	if err := json.Unmarshal([]byte(`{"id":12345,"n":"movie.mkv"}`), &file); err != nil {
		t.Fatalf("unmarshal share file: %v", err)
	}
	if got := shareFileReceiveID(file); got != "12345" {
		t.Fatalf("shareFileReceiveID=%q, want 12345", got)
	}
}

func TestExtractShareTopLevelNames(t *testing.T) {
	snap := &sdkdriver.ShareSnapResp{}
	snap.Data.List = []sdkdriver.ShareFile{
		{FileName: "Movie A"},
		{FileName: "Movie A"},
		{FileName: "Movie B.mkv"},
		{FileName: ""},
	}
	got := extractShareTopLevelNames(snap)
	want := []string{"Movie A", "Movie B.mkv"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestIsShareAlreadyReceived(t *testing.T) {
	err := errors.New(`{"state":false,"error":"文件已接收，无需重复接收！","errno":4200045}`)
	if !isShareAlreadyReceived(err) {
		t.Fatal("expected already received error to be accepted")
	}
}

func TestGetRootShareSnapWithRetryStopsOnRiskBlock(t *testing.T) {
	calls := 0
	blocked := errors.New(`<!doctypehtml><html lang="zh-cn"><title>405</title><img src="https://errors.aliyun.com/images/block.png"><textarea id="renderData">{"traceid":"2f6a1faf17833912276778439e1a76"}</textarea>: unexpected error`)

	_, _, err := getRootShareSnapWithRetryFunc(context.Background(), func() (*sdkdriver.ShareSnapResp, error) {
		calls++
		return nil, blocked
	})

	if !errors.Is(err, blocked) {
		t.Fatalf("err=%v, want blocked error", err)
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1", calls)
	}
}

func TestPostShareTransferQueueRunsJobsInOrder(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	done := make(chan struct{})

	var mu sync.Mutex
	var ran []int

	queue := newPostShareTransferQueue(func(job postShareTransferJob) {
		mu.Lock()
		ran = append(ran, job.TaskIndex)
		mu.Unlock()

		if job.TaskIndex == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		if job.TaskIndex == 2 {
			close(done)
		}
	})
	queue.debounce = 10 * time.Millisecond
	queue.maxWait = time.Second

	queue.Enqueue(postShareTransferJob{TaskIndex: 1})
	<-firstStarted
	queue.Enqueue(postShareTransferJob{TaskIndex: 2})

	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	beforeRelease := append([]int(nil), ran...)
	mu.Unlock()
	if !reflect.DeepEqual(beforeRelease, []int{1}) {
		t.Fatalf("second job ran before first completed: %v", beforeRelease)
	}

	close(releaseFirst)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("queued job did not run")
	}

	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(ran, []int{1, 2}) {
		t.Fatalf("jobs ran out of order: %v", ran)
	}
}

func TestPostShareTransferQueueMergesSameTaskBucket(t *testing.T) {
	done := make(chan postShareTransferJob, 1)
	queue := newPostShareTransferQueue(func(job postShareTransferJob) {
		done <- job
	})
	queue.debounce = 30 * time.Millisecond
	queue.maxWait = time.Second

	queue.Enqueue(postShareTransferJob{
		TaskIndex:        1,
		Task:             gcfg.OrganizerTask{DriverName: "main", SourcePath: "video/待整理"},
		StrmTasks:        []int{2},
		AutoOrganize:     true,
		AutoGenerateStrm: false,
		TMDBID:           100,
		MediaType:        "movie",
	})
	queue.Enqueue(postShareTransferJob{
		TaskIndex:        1,
		Task:             gcfg.OrganizerTask{DriverName: "main", SourcePath: "/video/待整理/"},
		StrmTasks:        []int{3, 2},
		AutoOrganize:     false,
		AutoGenerateStrm: true,
		TMDBID:           100,
		MediaType:        "movie",
	})

	select {
	case job := <-done:
		if job.TaskIndex != 1 {
			t.Fatalf("TaskIndex=%d, want 1", job.TaskIndex)
		}
		if !job.AutoOrganize || !job.AutoGenerateStrm {
			t.Fatalf("auto flags not merged: organize=%t strm=%t", job.AutoOrganize, job.AutoGenerateStrm)
		}
		if !reflect.DeepEqual(job.StrmTasks, []int{2, 3}) {
			t.Fatalf("StrmTasks=%v, want [2 3]", job.StrmTasks)
		}
		if job.TMDBID != 100 || job.MediaType != "movie" {
			t.Fatalf("hint not preserved: id=%d type=%q", job.TMDBID, job.MediaType)
		}
	case <-time.After(time.Second):
		t.Fatal("merged job did not run")
	}

	select {
	case job := <-done:
		t.Fatalf("expected one merged job, got extra: %+v", job)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestPostShareTransferQueueSeparatesSnapshots(t *testing.T) {
	done := make(chan uint, 2)
	queue := newPostShareTransferQueue(func(job postShareTransferJob) {
		done <- job.SnapshotID
	})
	queue.debounce = 10 * time.Millisecond
	queue.maxWait = time.Second

	job := postShareTransferJob{
		TaskIndex:  1,
		Task:       gcfg.OrganizerTask{DriverName: "main", SourcePath: "video/待整理"},
		TMDBID:     100,
		MediaType:  "movie",
		SnapshotID: 1,
	}
	queue.Enqueue(job)
	job.SnapshotID = 2
	queue.Enqueue(job)

	got := map[uint]int{}
	for range 2 {
		select {
		case id := <-done:
			got[id]++
		case <-time.After(time.Second):
			t.Fatalf("snapshot jobs=%v, want one each for 1 and 2", got)
		}
	}
	if !reflect.DeepEqual(got, map[uint]int{1: 1, 2: 1}) {
		t.Fatalf("snapshot jobs=%v, want one each for 1 and 2", got)
	}
}

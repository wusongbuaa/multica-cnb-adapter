package cnb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestClientSendsTheTokenAndEscapesTheRepoPath(t *testing.T) {
	var gotPath, gotAuth, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotAccept = r.URL.EscapedPath()+"?"+r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("Accept")
		_, _ = w.Write([]byte(`[{"number":"1"}]`))
	}))
	defer srv.Close()

	items, err := NewClient(srv.URL, "tok").ListPulls(context.Background(), "org/sub group/repo", 20)
	if err != nil || len(items) != 1 {
		t.Fatalf("items=%d err=%v", len(items), err)
	}
	if gotPath != "/org/sub%20group/repo/-/pulls?state=all&order_by=-updated_at&page_size=20" {
		t.Errorf("path = %s", gotPath)
	}
	if gotAuth != "Bearer tok" || gotAccept != "application/vnd.cnb.api+json" {
		t.Errorf("headers: %q %q", gotAuth, gotAccept)
	}
}

func TestNon2xxIsAStatusErrorAnd429IsRecognised(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"errcode":8}`))
	}))
	defer srv.Close()

	_, err := NewClient(srv.URL, "tok").GetPull(context.Background(), "org/repo", 7)
	if !IsRateLimited(err) {
		t.Fatalf("expected a rate-limit error, got %v", err)
	}
}

func TestPullDecodesBothEndpointShapes(t *testing.T) {
	for name, wantBody := range map[string]bool{"list-pulls.json": false, "get-pull-550.json": true} {
		raw, err := os.ReadFile("../testdata/cnb/" + name)
		if err != nil {
			t.Fatal(err)
		}
		var p Pull
		if name == "list-pulls.json" {
			var page []Pull
			if err := json.Unmarshal(raw, &page); err != nil {
				t.Fatal(err)
			}
			p = page[0]
		} else if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		if p.Number.Or(0) != 550 || p.RepoBlock().Path != "example-org/platform/demo-repo" {
			t.Errorf("%s: number=%v repo=%+v", name, p.Number, p.RepoBlock())
		}
		if (p.Body != "") != wantBody {
			t.Errorf("%s: body presence = %v", name, p.Body != "")
		}
	}
}

func TestMalformedFieldsDoNotFailThePull(t *testing.T) {
	var p Pull
	if err := json.Unmarshal([]byte(`{"number":"abc","head":"oops","base":[1]}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.Number.Valid || p.Head.SHA != "" || p.Number.Or(0) != 0 {
		t.Fatalf("got %+v", p)
	}
}

func TestPullFilesReadsTheLineCounts(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		_, _ = w.Write([]byte(`[{"filename":"a.go","status":"modify","additions":3,"deletions":"1","patch":"@@"},{"filename":"b","additions":null}]`))
	}))
	defer srv.Close()

	files, err := NewClient(srv.URL, "tok").PullFiles(context.Background(), "org/repo", 7)
	if err != nil || len(files) != 2 {
		t.Fatalf("files=%v err=%v", files, err)
	}
	if gotPath != "/org/repo/-/pulls/7/files" {
		t.Errorf("path = %s", gotPath)
	}
	if files[0].Additions.Or(-1) != 3 || files[0].Deletions.Or(-1) != 1 || files[1].Additions.Valid {
		t.Errorf("counts: %+v", files)
	}
}

func TestRepoPath(t *testing.T) {
	for raw, want := range map[string]string{
		"https://cnb.cool/org/group/Repo":     "org/group/Repo",
		"https://CNB.cool/org/repo.git/":      "org/repo",
		"https://github.com/org/repo.git":     "",
		"https://cnb.cool.example.com/org/re": "",
		"git@cnb.cool:org/repo.git":           "",
		"https://cnb.cool/org":                "",
	} {
		if got, ok := RepoPath("https://cnb.cool", raw); ok != (want != "") || (ok && got != want) {
			t.Errorf("RepoPath(%q) = %q, %v", raw, got, ok)
		}
	}
}

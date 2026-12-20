package web_test

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bookshelf/internal/config"
	"bookshelf/internal/db"
	"bookshelf/internal/mailer"
	"bookshelf/internal/web"
)

func TestReadingStyleAppliesToEveryExport(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{DataDir: dir, MaxUploadMB: 20}
	store, err := db.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv, err := web.NewServer(cfg, store, mailer.New(cfg))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	post := func(path string, form url.Values) {
		t.Helper()
		resp, err := client.PostForm(ts.URL+path, form)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s: status %d", path, resp.StatusCode)
		}
	}
	get := func(req *http.Request) []byte {
		t.Helper()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d", req.URL, resp.StatusCode)
		}
		return body
	}
	newReq := func(path string) *http.Request {
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		return req
	}

	post("/setup", url.Values{"name": {"A"}, "email": {"a@example.com"}, "device_type": {"pocketbook"}})
	user, err := store.GetUserByEmail("a@example.com")
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"META-INF/container.xml": `<container><rootfiles><rootfile full-path="c.opf"/></rootfiles></container>`,
		"c.opf":                  `<package><metadata/><manifest><item id="a" href="a.xhtml" media-type="application/xhtml+xml"/></manifest></package>`,
		"a.xhtml":                `<html><head><title/></head><body><p>Hello world</p></body></html>`,
	} {
		w, _ := zw.Create(name)
		_, _ = io.WriteString(w, body)
	}
	zw.Close()
	original := buf.Bytes()
	if err := os.WriteFile(filepath.Join(dir, "books", "x.epub"), original, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateBook(db.Book{Title: "X", FilePath: "books/x.epub", SHA256: "x", UploadedBy: user.ID}); err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(get(newReq("/books/1/download")), original) {
		t.Fatal("without a reading style the original must be delivered")
	}

	post("/settings/reading-style", url.Values{"font": {"atkinson"}, "line": {"1.4"}, "size": {"bogus"}})
	page := string(get(newReq("/settings")))
	if !strings.Contains(page, `value="atkinson" selected`) || !strings.Contains(page, `value="1.4" selected`) {
		t.Fatal("settings page does not show the saved style")
	}

	token, err := store.RotateOPDSToken(user.ID)
	if err != nil {
		t.Fatal(err)
	}
	opds := newReq("/opds/download/1")
	opds.SetBasicAuth("a@example.com", token)
	code, err := store.CreateTransferCode(1, user.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for name, req := range map[string]*http.Request{
		"download": newReq("/books/1/download"), "opds": opds, "go code": newReq("/go/" + code.Code),
	} {
		body := get(req)
		zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := zr.Open("bookshelf-style/AtkinsonHyperlegible-Regular.ttf"); err != nil {
			t.Errorf("%s was not restyled: %v", name, err)
		}
	}

	if !bytes.Equal(get(newReq("/books/1/download?original=1")), original) {
		t.Error("original=1 must deliver the original")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "books", "export-*")); len(left) != 0 {
		t.Errorf("temporary exports left behind: %v", left)
	}
}

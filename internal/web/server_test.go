package web_test

import (
	"archive/zip"
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"bookshelf/internal/config"
	"bookshelf/internal/db"
	"bookshelf/internal/mailer"
	"bookshelf/internal/web"
)

func makeEPUBBytes(t *testing.T, title, author string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name, body string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	add("mimetype", "application/epub+zip")
	add("META-INF/container.xml", `<?xml version="1.0"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles><rootfile full-path="content.opf" media-type="application/oebps-package+xml"/></rootfiles>
</container>`)
	add("content.opf", `<?xml version="1.0"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:title>`+title+`</dc:title>
    <dc:creator>`+author+`</dc:creator>
  </metadata>
  <manifest/>
</package>`)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestEndToEndFlow(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		Port:        "8080",
		DataDir:     dir,
		MaxUploadMB: 20,
	}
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

	// 1. Admin creates first account at /setup (no password needed)
	adminJar, _ := cookiejar.New(nil)
	adminClient := &http.Client{Jar: adminJar}
	resp, err := adminClient.PostForm(ts.URL+"/setup", url.Values{
		"name":         {"Claudius"},
		"email":        {"admin@example.com"},
		"device_type":  {"pocketbook"},
		"device_email": {"claudius@pbsync.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after setup, got %d", resp.StatusCode)
	}

	// 2. Admin generates an invite
	noRedirectAdmin := &http.Client{
		Jar: adminJar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err = noRedirectAdmin.PostForm(ts.URL+"/invites", url.Values{"note": {"Friend"}})
	if err != nil {
		t.Fatal(err)
	}
	loc := resp.Header.Get("Location")
	resp.Body.Close()
	u, _ := url.Parse(loc)
	inviteCode := u.Query().Get("new")
	if inviteCode == "" {
		t.Fatalf("expected invite code in redirect %q", loc)
	}

	// 3. Friend joins via invite link (no password)
	friendJar, _ := cookiejar.New(nil)
	friendClient := &http.Client{Jar: friendJar}
	resp, err = friendClient.PostForm(ts.URL+"/invite/"+inviteCode, url.Values{
		"name":        {"Lisa"},
		"email":       {"lisa@example.com"},
		"device_type": {"tolino"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after invite signup, got %d", resp.StatusCode)
	}

	// 4. Test passwordless login via 6-digit code
	friendUser, err := store.GetUserByEmail("lisa@example.com")
	if err != nil {
		t.Fatal(err)
	}
	lt, err := store.CreateLoginToken(friendUser.ID, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	codeJar, _ := cookiejar.New(nil)
	codeClient := &http.Client{Jar: codeJar}
	resp, err = codeClient.PostForm(ts.URL+"/login/verify", url.Values{
		"email": {"lisa@example.com"},
		"code":  {lt.Code},
	})
	if err != nil {
		t.Fatal(err)
	}
	pageBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(pageBytes), "Upload EPUB") {
		t.Fatalf("expected logged-in library after 6-digit code login")
	}

	// 5. Test passwordless login via magic link
	lt2, err := store.CreateLoginToken(friendUser.ID, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	magicJar, _ := cookiejar.New(nil)
	magicClient := &http.Client{Jar: magicJar}
	resp, err = magicClient.Get(ts.URL + "/login/magic/" + lt2.Token)
	if err != nil {
		t.Fatal(err)
	}
	pageBytes, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(pageBytes), "Upload EPUB") {
		t.Fatalf("expected logged-in library after magic link login")
	}

	// 6. Friend uploads an EPUB
	epubBytes := makeEPUBBytes(t, "Dune", "Frank Herbert")
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("files", "dune.epub")
	_, _ = part.Write(epubBytes)
	mw.Close()

	req, _ := http.NewRequest("POST", ts.URL+"/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err = friendClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	pageBytes, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(pageBytes), "Dune") || !strings.Contains(string(pageBytes), "Frank Herbert") {
		t.Fatalf("uploaded book not visible in library")
	}

	// 7. Friend generates a Tolino /go transfer code
	noRedirectFriend := &http.Client{
		Jar: friendJar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err = noRedirectFriend.PostForm(ts.URL+"/books/1/tolino-code", url.Values{"back": {"/"}})
	if err != nil {
		t.Fatal(err)
	}
	loc = resp.Header.Get("Location")
	resp.Body.Close()
	u, _ = url.Parse(loc)
	code := u.Query().Get("code")
	if len(code) != 4 {
		t.Fatalf("expected 4-char transfer code, got %q (loc=%q)", code, loc)
	}

	// 8. Unauthenticated Tolino browser redeems the 4-char code at /go
	tolinoClient := &http.Client{}
	resp, err = tolinoClient.PostForm(ts.URL+"/go", url.Values{"code": {strings.ToLower(code)}})
	if err != nil {
		t.Fatal(err)
	}
	downloaded, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Content-Type") != "application/epub+zip" {
		t.Fatalf("expected application/epub+zip, got %q", resp.Header.Get("Content-Type"))
	}
	if !bytes.Equal(downloaded, epubBytes) {
		t.Fatalf("downloaded epub bytes did not match uploaded epub")
	}

	// 9. OPDS feed works with generated OPDS token
	adminUser, _ := store.GetUserByEmail("admin@example.com")
	opdsToken, err := store.RotateOPDSToken(adminUser.ID)
	if err != nil {
		t.Fatal(err)
	}
	opdsReq, _ := http.NewRequest("GET", ts.URL+"/opds", nil)
	opdsReq.SetBasicAuth("admin@example.com", opdsToken)
	resp, err = tolinoClient.Do(opdsReq)
	if err != nil {
		t.Fatal(err)
	}
	opdsBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(opdsBody), "Dune") {
		t.Fatalf("unexpected OPDS response: status=%d body=%s", resp.StatusCode, string(opdsBody))
	}
}

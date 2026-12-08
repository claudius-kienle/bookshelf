package epub_test

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"

	"bookshelf/internal/epub"
)

func createSampleEPUB(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "sample.epub")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	zw := zip.NewWriter(f)
	addFile := func(name, content string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}

	addFile("mimetype", "application/epub+zip")
	addFile("META-INF/container.xml", `<?xml version="1.0"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`)
	addFile("OEBPS/content.opf", `<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:title>The Hitchhiker's Guide</dc:title>
    <dc:creator>Douglas Adams</dc:creator>
    <dc:description>&lt;p&gt;Don't &lt;b&gt;Panic&lt;/b&gt;.&lt;/p&gt;</dc:description>
    <dc:language>en</dc:language>
    <meta name="cover" content="cover-img"/>
  </metadata>
  <manifest>
    <item id="cover-img" href="images/cover.jpg" media-type="image/jpeg" properties="cover-image"/>
  </manifest>
</package>`)
	addFile("OEBPS/images/cover.jpg", "\xff\xd8\xff\xe0FAKEJPEG")

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseEPUB(t *testing.T) {
	dir := t.TempDir()
	path := createSampleEPUB(t, dir)

	meta, err := epub.Parse(path)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if meta.Title != "The Hitchhiker's Guide" {
		t.Errorf("got title %q", meta.Title)
	}
	if meta.Author != "Douglas Adams" {
		t.Errorf("got author %q", meta.Author)
	}
	if meta.Description != "Don't Panic ." && meta.Description != "Don't Panic." {
		t.Errorf("unexpected description %q", meta.Description)
	}
	if meta.Language != "en" {
		t.Errorf("got language %q", meta.Language)
	}
	if len(meta.CoverData) == 0 || meta.CoverExt != ".jpg" {
		t.Errorf("expected jpg cover, got len=%d ext=%q", len(meta.CoverData), meta.CoverExt)
	}
}

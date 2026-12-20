package epub

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const longText = "Es war einmal ein Absatz mit genug Text, um als Fließtext erkannt zu werden. "

func writeBook(t *testing.T, extra map[string]string, opfMeta string) string {
	t.Helper()
	files := map[string]string{
		"META-INF/container.xml": `<container xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="OEBPS/content.opf"/></rootfiles></container>`,
		"OEBPS/content.opf": `<opf:package xmlns:opf="http://www.idpf.org/2007/opf"><opf:metadata><opf:meta name="cover" content="c"></opf:meta>` + opfMeta + `</opf:metadata><opf:manifest>
<opf:item id="c" href="Text/ch%201.xhtml" media-type="application/xhtml+xml"/>
<opf:item id="t" href="Text/title.xhtml" media-type="application/xhtml+xml"/>
<opf:item id="s" href="s.css" media-type="text/css"/>
</opf:manifest></opf:package>`,
		"OEBPS/s.css": `/* p.first { font-size: 3em } */ @media amzn { p.first { font-size: 9em } }
p.indent { text-indent: 1em; line-height: 165% } p.first { font-size: 100% }
.small { font-size: .8em } .mid, .x { text-align: center }`,
		"OEBPS/Text/ch 1.xhtml": `<?xml version="1.0" encoding="utf-8"?><html xmlns="http://www.w3.org/1999/xhtml"><head><title>x</title><meta charset="utf-8"></meta></head><body class='ch'>
<h1>Kapitel&nbsp;1</h1><p class="first"><span class="drop">E</span>` + longText + `</p>
<p class="indent">` + strings.Repeat(longText, 5) + `</p><p class="indent"/>
<p class="small">` + longText + `</p><p class="mid">` + longText + `</p>
<p class="indent" style="text-align:right">` + longText + `</p>
<blockquote><p class="indent">` + longText + `</p></blockquote></body></html>`,
		"META-INF/":              "",
		"OEBPS/Text/title.xhtml": `<html><head></head><body><h1>Titel<br>Untertitel</h1></body></html>`,
	}
	for k, v := range extra {
		files[k] = v
	}
	p := filepath.Join(t.TempDir(), "in.epub")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, body)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

// restyle returns the output files by name, after checking the container format.
func restyle(t *testing.T, src string, s Style) map[string]string {
	t.Helper()
	var buf bytes.Buffer
	if err := Restyle(&buf, src, s); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if f := zr.File[0]; f.Name != "mimetype" || f.Method != zip.Store || string(buf.Bytes()[30:58]) != "mimetypeapplication/epub+zip" {
		t.Fatalf("mimetype must be the first, uncompressed entry, got %q", f.Name)
	}
	out := make(map[string]string)
	for _, f := range zr.File {
		if _, dup := out[f.Name]; dup {
			t.Fatalf("duplicate entry %s", f.Name)
		}
		data, err := readWhole(f)
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = string(data)
	}
	return out
}

func TestRestyle(t *testing.T) {
	src := writeBook(t, nil, "")
	before, _ := os.ReadFile(src)
	style := Style{Font: "libertine", Size: "100", Line: "1.4", Margin: "5", Align: "justify"}
	out := restyle(t, src, style)

	ch := out["OEBPS/Text/ch 1.xhtml"]
	for _, want := range []string{
		`<p class="bookshelf-text first">`,
		`<p class="bookshelf-text indent">Es`,
		`<body class='bookshelf-page ch'>`,
		`href="../bookshelf-style/style.css"/></head>`,
		// Special formatting stays untouched.
		`<p class="small">`, `<p class="mid">`, `<p class="indent" style=`,
		`<blockquote><p class="indent">`, `<p class="indent"/>`, `Kapitel&nbsp;1`,
	} {
		if !strings.Contains(ch, want) {
			t.Errorf("chapter lacks %s", want)
		}
	}
	if !strings.Contains(out["OEBPS/Text/title.xhtml"], "<link") {
		t.Error("title page with HTML-style <br> was not linked to the stylesheet")
	}
	if strings.Contains(out["OEBPS/Text/title.xhtml"], pageClass) {
		t.Error("title page must keep its margins")
	}

	css := out["OEBPS/bookshelf-style/style.css"]
	for _, want := range []string{"url(LinLibertine-Italic.otf)", "line-height: 1.4;", "padding-left: 5%;", "text-align: justify;"} {
		if !strings.Contains(css, want) {
			t.Errorf("stylesheet lacks %s", want)
		}
	}
	if _, ok := out["META-INF/"]; ok {
		t.Error("folder entry was copied")
	}
	if out["OEBPS/bookshelf-style/LinLibertine-Regular.otf"] == "" {
		t.Error("font is missing")
	}
	opf := out["OEBPS/content.opf"]
	if err := xml.Unmarshal([]byte(opf), new(opfPackage)); err != nil {
		t.Error(err)
	}
	if n := strings.Count(opf, `<opf:item id="bookshelf-style-`); n != 5 {
		t.Errorf("expected 5 new manifest items, got %d", n)
	}
	if after, _ := os.ReadFile(src); !bytes.Equal(before, after) {
		t.Error("original was modified")
	}
}

func TestRestyleTwice(t *testing.T) {
	var buf bytes.Buffer
	if err := Restyle(&buf, writeBook(t, nil, ""), Style{Font: "literata"}); err != nil {
		t.Fatal(err)
	}
	again := filepath.Join(t.TempDir(), "again.epub")
	if err := os.WriteFile(again, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	out := restyle(t, again, Style{Line: "1.5"})
	if n := strings.Count(out["OEBPS/Text/ch 1.xhtml"], "<link"); n != 1 {
		t.Errorf("expected 1 stylesheet link, got %d", n)
	}
	if n := strings.Count(out["OEBPS/content.opf"], "bookshelf-style-"); n != 1 {
		t.Errorf("expected 1 manifest item, got %d", n)
	}
	if _, ok := out["OEBPS/bookshelf-style/Literata-Regular.ttf"]; ok {
		t.Error("font of the earlier style is still there")
	}
}

func TestRestyleOnlyChangesWhatIsSet(t *testing.T) {
	css := Style{Line: "1.5"}.css()
	for _, no := range []string{"font", "text-align", "padding"} {
		if strings.Contains(css, no) {
			t.Errorf("stylesheet must not set %s:\n%s", no, css)
		}
	}
}

func TestRestyleRefuses(t *testing.T) {
	encrypted := `<encryption><EncryptedData><EncryptionMethod Algorithm="http://www.w3.org/2001/04/xmlenc#aes128-cbc"/></EncryptedData></encryption>`
	for name, src := range map[string]string{
		"encrypted":    writeBook(t, map[string]string{"META-INF/encryption.xml": encrypted}, ""),
		"rights":       writeBook(t, map[string]string{"META-INF/rights.xml": "<x/>"}, ""),
		"fixed layout": writeBook(t, nil, `<opf:meta property="rendition:layout">pre-paginated</opf:meta>`),
	} {
		if err := Restyle(io.Discard, src, Style{Line: "1.5"}); !errors.Is(err, ErrNotStylable) {
			t.Errorf("%s: expected ErrNotStylable, got %v", name, err)
		}
	}
}

func TestStyleNormalize(t *testing.T) {
	got := Style{Font: "../x", Size: "100", Line: "1.4;}", Margin: "5", Align: "justify"}.Normalize()
	if want := (Style{Size: "100", Margin: "5", Align: "justify"}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

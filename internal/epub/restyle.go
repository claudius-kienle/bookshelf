package epub

import (
	"archive/zip"
	"bytes"
	"embed"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

//go:embed fonts
var fontFS embed.FS

// ErrNotStylable marks books that must be delivered unchanged, e.g. because
// they have a fixed layout, are encrypted, or contain no recognizable body text.
var ErrNotStylable = errors.New("book cannot be restyled")

// Option is one allowed value of a Style field, for use in forms.
type Option struct {
	Value string
	Label string
}

// Style is a reader's preferred formatting. An empty field keeps what the publisher chose.
type Style struct {
	Font   string `json:"font,omitempty"`
	Size   string `json:"size,omitempty"`   // percent
	Line   string `json:"line,omitempty"`   // unitless line-height
	Margin string `json:"margin,omitempty"` // percent of page width
	Align  string `json:"align,omitempty"`
}

var (
	FontOptions = []Option{
		{"", "Publisher's font"},
		{"libertine", "Linux Libertine (classic, compact)"},
		{"literata", "Literata (modern book serif)"},
		{"atkinson", "Atkinson Hyperlegible (clear sans serif)"},
	}
	SizeOptions = []Option{
		{"", "Publisher's size"}, {"80", "80 %"}, {"90", "90 %"}, {"100", "100 % (same base size in every book)"},
		{"110", "110 %"}, {"120", "120 %"}, {"135", "135 %"}, {"150", "150 %"},
	}
	LineOptions = []Option{
		{"", "Publisher's spacing"}, {"1.2", "1.2 (tight)"}, {"1.3", "1.3"}, {"1.4", "1.4 (normal)"},
		{"1.5", "1.5"}, {"1.65", "1.65 (loose)"}, {"1.8", "1.8 (very loose)"},
	}
	MarginOptions = []Option{
		{"", "Publisher's margins"}, {"0", "None"}, {"3", "Narrow"}, {"5", "Medium"}, {"8", "Wide"},
	}
	AlignOptions = []Option{
		{"", "Publisher's alignment"}, {"left", "Left"}, {"justify", "Justified"},
	}

	fontFiles = map[string]string{
		"libertine": "LinLibertine-%s.otf",
		"literata":  "Literata-%s.ttf",
		"atkinson":  "AtkinsonHyperlegible-%s.ttf",
	}
	fontFaces = []struct{ name, style, weight string }{
		{"Regular", "normal", "normal"},
		{"Italic", "italic", "normal"},
		{"Bold", "normal", "bold"},
		{"BoldItalic", "italic", "bold"},
	}
)

// Normalize drops every value that is not one of the offered options.
func (s Style) Normalize() Style {
	pick := func(v string, opts []Option) string {
		if slices.ContainsFunc(opts, func(o Option) bool { return o.Value == v }) {
			return v
		}
		return ""
	}
	return Style{
		Font:   pick(s.Font, FontOptions),
		Size:   pick(s.Size, SizeOptions),
		Line:   pick(s.Line, LineOptions),
		Margin: pick(s.Margin, MarginOptions),
		Align:  pick(s.Align, AlignOptions),
	}
}

// IsZero reports whether the style leaves books as the publisher made them.
func (s Style) IsZero() bool { return s == Style{} }

const (
	maxTextFile = 32 << 20
	styleDir    = "bookshelf-style"
	textClass   = "bookshelf-text" // marks running-text paragraphs
	pageClass   = "bookshelf-page" // marks the body of documents that contain them
	fontFamily  = "BookshelfReader"
)

// css builds the stylesheet. Every declaration is written with and without
// !important because some e-reader engines discard declarations that use it.
func (s Style) css() string {
	var b strings.Builder
	rule := func(selector string, decls ...string) {
		b.WriteString(selector + " {\n")
		for _, d := range decls {
			fmt.Fprintf(&b, "  %s;\n  %s !important;\n", d, d)
		}
		b.WriteString("}\n")
	}
	body, page, text := "html body", "html body."+pageClass, ""
	for _, el := range []string{"p", "div"} {
		if text != "" {
			text += ", "
		}
		text += page + " " + el + "." + textClass
	}

	if s.Font != "" {
		for _, f := range fontFaces {
			fmt.Fprintf(&b, "@font-face {\n  font-family: %q;\n  font-style: %s;\n  font-weight: %s;\n  src: url(%s);\n}\n",
				fontFamily, f.style, f.weight, fmt.Sprintf(fontFiles[s.Font], f.name))
		}
		generic := "serif"
		if s.Font == "atkinson" {
			generic = "sans-serif"
		}
		rule(body+", "+text, fmt.Sprintf("font-family: %q, %s", fontFamily, generic))
	}
	if s.Size != "" {
		rule(body, "font-size: "+s.Size+"%")
		rule(text, "font-size: 1em")
	}
	if s.Line != "" {
		rule(body+", "+text, "line-height: "+s.Line)
	}
	if s.Margin != "" {
		rule(page, "margin-left: 0", "margin-right: 0", "padding-left: "+s.Margin+"%", "padding-right: "+s.Margin+"%")
	}
	if s.Align != "" {
		rule(text, "text-align: "+s.Align)
	}
	return b.String()
}

// Restyle writes a copy of the EPUB at srcPath to w, formatted according to s.
// Headings, images, drop caps and specially formatted paragraphs keep their look.
func Restyle(w io.Writer, srcPath string, s Style) error {
	zr, err := zip.OpenReader(srcPath)
	if err != nil {
		return fmt.Errorf("open epub: %w", err)
	}
	defer zr.Close()

	files := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		files[f.Name] = f
	}
	if err := checkStylable(files); err != nil {
		return err
	}

	opfPath, opf, err := readOPF(files)
	if err != nil {
		return err
	}
	var pkg opfPackage
	if err := xml.Unmarshal(opf, &pkg); err != nil {
		return fmt.Errorf("parse OPF: %w", err)
	}
	opfDir := path.Dir(opfPath)

	var css []cssRule
	docs := make(map[string]*document)
	for _, item := range pkg.Manifest.Items {
		href, err := url.PathUnescape(item.Href)
		if err != nil {
			continue
		}
		name := path.Join(opfDir, href)
		f, ok := files[name]
		if !ok {
			continue
		}
		switch item.MediaType {
		case "text/css":
			data, err := readWhole(f)
			if err != nil {
				return err
			}
			css = append(css, parseCSS(string(data))...)
		case "application/xhtml+xml":
			if slices.Contains(strings.Fields(item.Properties), "nav") {
				continue
			}
			data, err := readWhole(f)
			if err != nil {
				return err
			}
			data = oldLinkRe.ReplaceAll(data, nil)
			// A document we cannot parse is passed through unchanged.
			if doc, err := parseDocument(data); err == nil {
				docs[name] = doc
			}
		}
	}

	textKinds := findTextKinds(docs, css)
	if len(textKinds) == 0 {
		return fmt.Errorf("%w: no body text found", ErrNotStylable)
	}

	styleRoot := path.Join(opfDir, styleDir)
	replaced := make(map[string][]byte, len(docs)+1)
	for name, doc := range docs {
		rel, err := filepath.Rel(path.Dir(name), path.Join(styleRoot, "style.css"))
		if err != nil {
			return err
		}
		replaced[name] = doc.apply(textKinds, filepath.ToSlash(rel))
	}

	opf = oldItemRe.ReplaceAll(opf, nil)
	added := map[string][]byte{"style.css": []byte(s.css())}
	order := []string{"style.css"}
	if s.Font != "" {
		for _, face := range fontFaces {
			name := fmt.Sprintf(fontFiles[s.Font], face.name)
			data, err := fontFS.ReadFile("fonts/" + name)
			if err != nil {
				return err
			}
			added[name] = data
			order = append(order, name)
		}
	}
	if replaced[opfPath], err = addToManifest(opf, order); err != nil {
		return err
	}

	return writeEPUB(w, zr.File, replaced, styleRoot, order, added)
}

func checkStylable(files map[string]*zip.File) error {
	if _, ok := files["META-INF/rights.xml"]; ok {
		return fmt.Errorf("%w: copy protected", ErrNotStylable)
	}
	if f, ok := files["META-INF/encryption.xml"]; ok {
		data, err := readWhole(f)
		if err != nil {
			return err
		}
		// Obfuscated fonts are harmless; any other encryption is not.
		for _, m := range encryptionRe.FindAllSubmatch(data, -1) {
			alg := string(m[1])
			if alg != "http://www.idpf.org/2008/embedding" && alg != "http://ns.adobe.com/pdf/enc#RC" {
				return fmt.Errorf("%w: encrypted content", ErrNotStylable)
			}
		}
	}
	if f, ok := files["META-INF/com.apple.ibooks.display-options.xml"]; ok {
		data, err := readWhole(f)
		if err != nil {
			return err
		}
		if appleFixedRe.Match(data) {
			return fmt.Errorf("%w: fixed layout", ErrNotStylable)
		}
	}
	return nil
}

var (
	encryptionRe = regexp.MustCompile(`EncryptionMethod[^>]*Algorithm\s*=\s*["']([^"']*)["']`)
	appleFixedRe = regexp.MustCompile(`name\s*=\s*["']fixed-layout["'][^>]*>\s*true\s*<`)
	opfFixedRe   = regexp.MustCompile(`rendition:layout["'][^>]*>\s*pre-paginated\s*<|name\s*=\s*["']fixed-layout["'][^>]*content\s*=\s*["']true["']`)
)

// These match what an earlier export added, in case someone uploads a restyled book.
var (
	oldLinkRe = regexp.MustCompile(`<link rel="stylesheet" type="text/css" href="[^"]*` + styleDir + `/style\.css"/>`)
	oldItemRe = regexp.MustCompile(`<(?:[\w-]+:)?item id="bookshelf-style-\d+"[^>]*/>\n?`)
)

func readOPF(files map[string]*zip.File) (string, []byte, error) {
	cf, ok := files["META-INF/container.xml"]
	if !ok {
		return "", nil, errors.New("missing META-INF/container.xml")
	}
	data, err := readWhole(cf)
	if err != nil {
		return "", nil, err
	}
	var c containerXML
	if err := xml.Unmarshal(data, &c); err != nil {
		return "", nil, fmt.Errorf("parse container.xml: %w", err)
	}
	if len(c.Rootfiles) == 0 {
		return "", nil, errors.New("no rootfile in container.xml")
	}
	name := c.Rootfiles[0].FullPath
	f, ok := files[name]
	if !ok {
		return "", nil, fmt.Errorf("missing OPF file %q", name)
	}
	opf, err := readWhole(f)
	if err != nil {
		return "", nil, err
	}
	if opfFixedRe.Match(opf) {
		return "", nil, fmt.Errorf("%w: fixed layout", ErrNotStylable)
	}
	return name, opf, nil
}

// readWhole reads a text file and, unlike readZipFile, never returns truncated data.
func readWhole(f *zip.File) ([]byte, error) {
	data, err := readZipFile(f, maxTextFile+1)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", f.Name, err)
	}
	if len(data) > maxTextFile {
		return nil, fmt.Errorf("%s is too large", f.Name)
	}
	return data, nil
}

func writeEPUB(w io.Writer, entries []*zip.File, replaced map[string][]byte, styleRoot string, order []string, added map[string][]byte) error {
	zw := zip.NewWriter(w)

	// The EPUB container format requires an uncompressed mimetype entry up front.
	mimetype := []byte("application/epub+zip")
	mw, err := zw.CreateRaw(&zip.FileHeader{
		Name:               "mimetype",
		Method:             zip.Store,
		CRC32:              crc32.ChecksumIEEE(mimetype),
		CompressedSize64:   uint64(len(mimetype)),
		UncompressedSize64: uint64(len(mimetype)),
	})
	if err != nil {
		return err
	}
	if _, err := mw.Write(mimetype); err != nil {
		return err
	}

	put := func(name string, data []byte) error {
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
		if err != nil {
			return err
		}
		_, err = fw.Write(data)
		return err
	}
	for _, f := range entries {
		// Folder entries are optional, and some carry data that zip.Writer refuses to copy.
		if f.Name == "mimetype" || strings.HasSuffix(f.Name, "/") || strings.HasPrefix(f.Name, styleRoot+"/") {
			continue
		}
		if data, ok := replaced[f.Name]; ok {
			err = put(f.Name, data)
		} else {
			err = zw.Copy(f)
		}
		if err != nil {
			return fmt.Errorf("write %s: %w", f.Name, err)
		}
	}
	for _, name := range order {
		if err := put(path.Join(styleRoot, name), added[name]); err != nil {
			return err
		}
	}
	return zw.Close()
}

// --- Markup editing ---
//
// Documents are edited by inserting text at byte offsets rather than being
// re-serialized, so everything else stays exactly as the publisher wrote it.

type insertion struct {
	at   int
	text string
}

func insertAll(data []byte, ins []insertion) []byte {
	slices.SortStableFunc(ins, func(a, b insertion) int { return a.at - b.at })
	var out bytes.Buffer
	pos := 0
	for _, in := range ins {
		out.Write(data[pos:in.at])
		out.WriteString(in.text)
		pos = in.at
	}
	out.Write(data[pos:])
	return out.Bytes()
}

func newDecoder(data []byte) *xml.Decoder {
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = false
	d.Entity = xml.HTMLEntity
	// Offsets and ASCII markup are all that matters, so single-byte charsets can pass as they are.
	d.CharsetReader = func(charset string, r io.Reader) (io.Reader, error) {
		if strings.HasPrefix(strings.ToLower(charset), "utf-16") {
			return nil, errors.New("UTF-16 is not supported")
		}
		return r, nil
	}
	return d
}

// block is a p or div element that directly contains text.
type block struct {
	start, end int // byte range of the start tag
	element    string
	class      string
	textLen    int
}

func (b block) kind() string { return b.element + "|" + b.class }

type document struct {
	data               []byte
	headEnd            int // offset of </head>
	bodyStart, bodyEnd int // byte range of the <body> tag
	blocks             []*block
}

// Text inside these elements is not running text.
var specialElements = map[string]bool{
	"blockquote": true, "aside": true, "table": true, "ul": true, "ol": true, "dl": true, "nav": true,
	"figure": true, "header": true, "footer": true, "pre": true, "svg": true, "math": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
}

func parseDocument(data []byte) (*document, error) {
	doc, err := scanDocument(data, nil)
	if err != nil {
		// Tolerate HTML-style void elements such as <br> without a slash.
		doc, err = scanDocument(data, xml.HTMLAutoClose)
	}
	return doc, err
}

func scanDocument(data []byte, autoClose []string) (*document, error) {
	doc := &document{data: data, headEnd: -1, bodyStart: -1}
	type open struct {
		block   *block // nearest enclosing p or div
		special bool
	}
	var stack []open
	top := func() open {
		if len(stack) == 0 {
			return open{}
		}
		return stack[len(stack)-1]
	}

	d := newDecoder(data)
	d.AutoClose = autoClose
	for {
		start := int(d.InputOffset())
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		end := int(d.InputOffset())

		switch t := tok.(type) {
		case xml.StartElement:
			cur := top()
			name := t.Name.Local
			cur.special = cur.special || specialElements[name]
			switch name {
			case "body":
				doc.bodyStart, doc.bodyEnd = start, end
			case "p", "div":
				b := &block{start: start, end: end, element: name}
				inline := ""
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "class":
						b.class = strings.Join(strings.Fields(a.Value), " ")
					case "style":
						inline = a.Value
					}
				}
				cur.block = b
				// Inline formatting means that this paragraph is special on purpose.
				if !cur.special && !inlineFormatRe.MatchString(inline) {
					doc.blocks = append(doc.blocks, b)
				}
			}
			stack = append(stack, cur)
		case xml.EndElement:
			if t.Name.Local == "head" && end > start {
				doc.headEnd = start
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if b := top().block; b != nil {
				b.textLen += len(bytes.TrimSpace(t))
			}
		}
	}
	if doc.headEnd < 0 || doc.bodyStart < 0 {
		return nil, errors.New("document has no head or body")
	}
	return doc, nil
}

var (
	inlineFormatRe = regexp.MustCompile(`(?i)(font|line-height|text-align)`)
	classAttrRe    = regexp.MustCompile(`\sclass\s*=\s*["']`)
)

// addClass returns the insertion that adds a class to the start tag at data[start:end].
func addClass(data []byte, start, end int, class string) insertion {
	tag := data[start:end]
	if m := classAttrRe.FindIndex(tag); m != nil {
		return insertion{start + m[1], class + " "}
	}
	nameEnd := bytes.IndexAny(tag, " \t\r\n/>")
	return insertion{start + nameEnd, ` class="` + class + `"`}
}

func (doc *document) apply(textKinds map[string]bool, cssHref string) []byte {
	ins := []insertion{{doc.headEnd, `<link rel="stylesheet" type="text/css" href="` + cssHref + `"/>`}}
	found := false
	for _, b := range doc.blocks {
		if b.textLen > 0 && textKinds[b.kind()] {
			ins = append(ins, addClass(doc.data, b.start, b.end, textClass))
			found = true
		}
	}
	if found {
		ins = append(ins, addClass(doc.data, doc.bodyStart, doc.bodyEnd, pageClass))
	}
	return insertAll(doc.data, ins)
}

func addToManifest(opf []byte, names []string) ([]byte, error) {
	d := newDecoder(opf)
	for {
		start := int(d.InputOffset())
		tok, err := d.Token()
		if err != nil {
			return nil, fmt.Errorf("find end of OPF manifest: %w", err)
		}
		end, ok := tok.(xml.EndElement)
		if !ok || end.Name.Local != "manifest" {
			continue
		}
		// Reuse the namespace prefix of </opf:manifest>, if there is one.
		tag := string(opf[start:d.InputOffset()])
		prefix := ""
		if i := strings.Index(tag, ":"); i > 0 {
			prefix = strings.TrimSpace(strings.TrimPrefix(tag[:i+1], "</"))
		}
		var items strings.Builder
		for i, name := range names {
			mediaType := "application/vnd.ms-opentype"
			if strings.HasSuffix(name, ".css") {
				mediaType = "text/css"
			}
			fmt.Fprintf(&items, "<%sitem id=\"bookshelf-style-%d\" href=\"%s/%s\" media-type=\"%s\"/>\n", prefix, i, styleDir, name, mediaType)
		}
		return insertAll(opf, []insertion{{start, items.String()}}), nil
	}
}

// --- Finding the running text ---

// findTextKinds returns the element/class combinations used for running text:
// the one that holds the most text, plus those that share its basic look, such
// as the unindented first paragraph of a chapter.
func findTextKinds(docs map[string]*document, css []cssRule) map[string]bool {
	lengths := make(map[string]int)
	blocks := make(map[string]*block)
	total := 0
	for _, doc := range docs {
		for _, b := range doc.blocks {
			lengths[b.kind()] += b.textLen
			blocks[b.kind()] = b
			total += b.textLen
		}
	}
	if total == 0 {
		return nil
	}

	main := ""
	for kind, n := range lengths {
		if main == "" || n > lengths[main] || n == lengths[main] && kind < main {
			main = kind
		}
	}
	mainLook := lookOf(blocks[main], css)

	kinds := map[string]bool{main: true}
	for kind, n := range lengths {
		b := blocks[kind]
		if b.element != blocks[main].element || n*500 < total {
			continue
		}
		look := lookOf(b, css)
		if look == mainLook && !look.offset {
			kinds[kind] = true
		}
	}
	return kinds
}

type look struct {
	size, family string
	offset       bool // centered or right-aligned
}

func lookOf(b *block, css []cssRule) look {
	l := look{size: "1em"}
	classes := strings.Fields(b.class)
	for _, r := range css {
		if r.element != "" && r.element != b.element {
			continue
		}
		if r.element == "" && len(r.classes) == 0 {
			continue
		}
		if slices.ContainsFunc(r.classes, func(c string) bool { return !slices.Contains(classes, c) }) {
			continue
		}
		if v, ok := r.decls["font-size"]; ok {
			if v == "100%" || v == "1.0em" || v == "inherit" {
				v = "1em"
			}
			l.size = v
		}
		if v, ok := r.decls["font-family"]; ok && v != "inherit" {
			l.family = v
		}
		if v, ok := r.decls["text-align"]; ok {
			l.offset = v == "center" || v == "right" || v == "end"
		}
	}
	return l
}

// cssRule is a rule with a simple selector such as p, .indent or p.indent.
type cssRule struct {
	element string
	classes []string
	decls   map[string]string
}

var (
	cssCommentRe   = regexp.MustCompile(`(?s)/\*.*?\*/`)
	simpleSelRe    = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9]*)?((?:\.[\w-]+)*)$`)
	cssImportantRe = regexp.MustCompile(`\s*!\s*important$`)
)

// parseCSS extracts the rules with simple selectors. At-rules are ignored, as
// are complex selectors: they do not describe ordinary paragraphs.
func parseCSS(src string) []cssRule {
	src = cssCommentRe.ReplaceAllString(src, "")
	var rules []cssRule
	for {
		open := strings.IndexByte(src, '{')
		if open < 0 {
			return rules
		}
		prelude := src[:open]
		if i := strings.LastIndexByte(prelude, ';'); i >= 0 {
			prelude = prelude[i+1:] // skip @import and @charset
		}
		prelude = strings.TrimSpace(prelude)

		depth, end := 1, open+1
		for ; end < len(src) && depth > 0; end++ {
			switch src[end] {
			case '{':
				depth++
			case '}':
				depth--
			}
		}
		body := strings.TrimSuffix(src[open+1:end], "}")
		src = src[end:]
		if strings.HasPrefix(prelude, "@") {
			continue
		}

		decls := make(map[string]string)
		for _, d := range strings.Split(body, ";") {
			if k, v, ok := strings.Cut(d, ":"); ok {
				v = strings.ToLower(strings.TrimSpace(v))
				decls[strings.ToLower(strings.TrimSpace(k))] = cssImportantRe.ReplaceAllString(v, "")
			}
		}
		for _, sel := range strings.Split(prelude, ",") {
			if m := simpleSelRe.FindStringSubmatch(strings.TrimSpace(sel)); m != nil && m[0] != "" {
				rules = append(rules, cssRule{
					element: strings.ToLower(m[1]),
					classes: strings.FieldsFunc(m[2], func(r rune) bool { return r == '.' }),
					decls:   decls,
				})
			}
		}
	}
}

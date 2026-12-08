package epub

import (
	"archive/zip"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
)

type Metadata struct {
	Title       string
	Author      string
	Description string
	Language    string
	CoverData   []byte
	CoverExt    string
}

type containerXML struct {
	Rootfiles []struct {
		FullPath string `xml:"full-path,attr"`
	} `xml:"rootfiles>rootfile"`
}

type opfPackage struct {
	Metadata struct {
		Titles       []string `xml:"title"`
		Creators     []string `xml:"creator"`
		Descriptions []string `xml:"description"`
		Languages    []string `xml:"language"`
		Metas        []struct {
			Name    string `xml:"name,attr"`
			Content string `xml:"content,attr"`
		} `xml:"meta"`
	} `xml:"metadata"`
	Manifest struct {
		Items []struct {
			ID         string `xml:"id,attr"`
			Href       string `xml:"href,attr"`
			MediaType  string `xml:"media-type,attr"`
			Properties string `xml:"properties,attr"`
		} `xml:"item"`
	} `xml:"manifest"`
}

var htmlTagRe = regexp.MustCompile(`<[^>]*>`)

// Parse extracts metadata and cover image from an EPUB file on disk.
func Parse(filePath string) (Metadata, error) {
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return Metadata{}, fmt.Errorf("not a valid zip/epub file: %w", err)
	}
	defer zr.Close()

	files := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		files[f.Name] = f
	}

	containerFile, ok := files["META-INF/container.xml"]
	if !ok {
		return Metadata{}, errors.New("missing META-INF/container.xml: not a valid EPUB")
	}

	containerBytes, err := readZipFile(containerFile, 1<<20)
	if err != nil {
		return Metadata{}, fmt.Errorf("read container.xml: %w", err)
	}

	var container containerXML
	if err := xml.Unmarshal(containerBytes, &container); err != nil {
		return Metadata{}, fmt.Errorf("parse container.xml: %w", err)
	}
	if len(container.Rootfiles) == 0 || container.Rootfiles[0].FullPath == "" {
		return Metadata{}, errors.New("no rootfile found in container.xml")
	}

	opfPath := container.Rootfiles[0].FullPath
	opfFile, ok := files[opfPath]
	if !ok {
		return Metadata{}, fmt.Errorf("missing OPF file %q", opfPath)
	}

	opfBytes, err := readZipFile(opfFile, 4<<20)
	if err != nil {
		return Metadata{}, fmt.Errorf("read OPF: %w", err)
	}

	var pkg opfPackage
	if err := xml.Unmarshal(opfBytes, &pkg); err != nil {
		return Metadata{}, fmt.Errorf("parse OPF: %w", err)
	}

	var meta Metadata
	if len(pkg.Metadata.Titles) > 0 {
		meta.Title = strings.TrimSpace(pkg.Metadata.Titles[0])
	}
	if len(pkg.Metadata.Creators) > 0 {
		authors := make([]string, 0, len(pkg.Metadata.Creators))
		for _, a := range pkg.Metadata.Creators {
			if s := strings.TrimSpace(a); s != "" {
				authors = append(authors, s)
			}
		}
		meta.Author = strings.Join(authors, ", ")
	}
	if len(pkg.Metadata.Descriptions) > 0 {
		raw := htmlTagRe.ReplaceAllString(pkg.Metadata.Descriptions[0], " ")
		meta.Description = strings.Join(strings.Fields(raw), " ")
	}
	if len(pkg.Metadata.Languages) > 0 {
		meta.Language = strings.TrimSpace(pkg.Metadata.Languages[0])
	}

	// Find cover image: EPUB 3 properties="cover-image" first, then EPUB 2 <meta name="cover" content="id">
	coverID := ""
	for _, m := range pkg.Metadata.Metas {
		if strings.EqualFold(m.Name, "cover") && m.Content != "" {
			coverID = m.Content
			break
		}
	}

	opfDir := path.Dir(opfPath)
	var coverHref, coverMime string
	for _, item := range pkg.Manifest.Items {
		if strings.Contains(item.Properties, "cover-image") && strings.HasPrefix(item.MediaType, "image/") {
			coverHref = item.Href
			coverMime = item.MediaType
			break
		}
	}
	if coverHref == "" && coverID != "" {
		for _, item := range pkg.Manifest.Items {
			if item.ID == coverID && strings.HasPrefix(item.MediaType, "image/") {
				coverHref = item.Href
				coverMime = item.MediaType
				break
			}
		}
	}
	// Fallback: look for any manifest item with "cover" in ID or href that is an image
	if coverHref == "" {
		for _, item := range pkg.Manifest.Items {
			if strings.HasPrefix(item.MediaType, "image/") &&
				(strings.Contains(strings.ToLower(item.ID), "cover") || strings.Contains(strings.ToLower(item.Href), "cover")) {
				coverHref = item.Href
				coverMime = item.MediaType
				break
			}
		}
	}

	if coverHref != "" {
		fullCoverPath := coverHref
		if opfDir != "." && opfDir != "" {
			fullCoverPath = path.Clean(opfDir + "/" + coverHref)
		}
		if cf, ok := files[fullCoverPath]; ok {
			if data, err := readZipFile(cf, 10<<20); err == nil && len(data) > 0 {
				meta.CoverData = data
				meta.CoverExt = extFromMime(coverMime, coverHref)
			}
		}
	}

	return meta, nil
}

func readZipFile(f *zip.File, maxBytes int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, maxBytes))
}

func extFromMime(mime, href string) string {
	switch strings.ToLower(mime) {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	}
	if ext := strings.ToLower(path.Ext(href)); ext != "" {
		return ext
	}
	return ".jpg"
}

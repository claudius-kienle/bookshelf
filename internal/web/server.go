package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"bookshelf/internal/config"
	"bookshelf/internal/db"
	"bookshelf/internal/epub"
	"bookshelf/internal/mailer"
)

//go:embed templates/*.html static/*
var assets embed.FS

const (
	sessionCookieName = "bookshelf_session"
	einkCookieName    = "bookshelf_eink"
	sessionTTL        = 30 * 24 * time.Hour
	loginTokenTTL     = 15 * time.Minute
	transferCodeTTL   = 15 * time.Minute
	inviteTTL         = 14 * 24 * time.Hour
)

type Server struct {
	cfg    config.Config
	store  *db.Store
	mailer *mailer.Mailer
	tmpls  map[string]*template.Template
	mux    *http.ServeMux
}

func NewServer(cfg config.Config, store *db.Store, m *mailer.Mailer) (*Server, error) {
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "books"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "covers"), 0o755); err != nil {
		return nil, err
	}

	funcMap := template.FuncMap{
		"formatBytes": formatBytes,
		"formatDate": func(t time.Time) string {
			return t.Local().Format("2006-01-02")
		},
		"isExpired": func(t time.Time) bool {
			return time.Now().UTC().After(t)
		},
		"initials": func(s string) string {
			parts := strings.Fields(s)
			if len(parts) == 0 {
				return "?"
			}
			r := []rune(parts[0])
			out := string(r[0])
			if len(parts) > 1 {
				r2 := []rune(parts[len(parts)-1])
				out += string(r2[0])
			}
			return strings.ToUpper(out)
		},
	}

	pages := []string{
		"setup.html",
		"login.html",
		"login_verify.html",
		"invite_accept.html",
		"library.html",
		"book.html",
		"upload.html",
		"settings.html",
		"invites.html",
	}

	tmpls := make(map[string]*template.Template, len(pages)+1)
	for _, p := range pages {
		t, err := template.New("base.html").Funcs(funcMap).ParseFS(assets, "templates/base.html", "templates/"+p)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", p, err)
		}
		tmpls[p] = t
	}
	// Standalone minimal e-ink page for /go (no base layout needed, ultra-fast)
	goTmpl, err := template.New("go.html").Funcs(funcMap).ParseFS(assets, "templates/go.html")
	if err != nil {
		return nil, fmt.Errorf("parse go.html: %w", err)
	}
	tmpls["go.html"] = goTmpl

	s := &Server{
		cfg:    cfg,
		store:  store,
		mailer: m,
		tmpls:  tmpls,
		mux:    http.NewServeMux(),
	}
	s.routes()
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Toggle e-ink mode via ?eink=1 or ?eink=0
	if v := r.URL.Query().Get("eink"); v == "1" || v == "0" {
		http.SetCookie(w, &http.Cookie{
			Name:     einkCookieName,
			Value:    v,
			Path:     "/",
			MaxAge:   365 * 24 * 3600,
			SameSite: http.SameSiteLaxMode,
		})
		q := r.URL.Query()
		q.Del("eink")
		target := r.URL.Path
		if encoded := q.Encode(); encoded != "" {
			target += "?" + encoded
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	// Static assets
	s.mux.Handle("GET /static/", http.FileServer(http.FS(assets)))

	// Health check for k3s probes
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	// Public auth & setup
	s.mux.HandleFunc("GET /setup", s.handleSetupPage)
	s.mux.HandleFunc("POST /setup", s.handleSetupSubmit)
	s.mux.HandleFunc("GET /login", s.handleLoginPage)
	s.mux.HandleFunc("POST /login", s.handleLoginSubmit)
	s.mux.HandleFunc("GET /login/verify", s.handleLoginVerifyPage)
	s.mux.HandleFunc("POST /login/verify", s.handleLoginVerifySubmit)
	s.mux.HandleFunc("GET /login/magic/{token}", s.handleLoginMagic)
	s.mux.HandleFunc("POST /logout", s.handleLogout)
	s.mux.HandleFunc("GET /invite/{code}", s.handleInviteAcceptPage)
	s.mux.HandleFunc("POST /invite/{code}", s.handleInviteAcceptSubmit)

	// Tolino / e-ink short-code transfer (public, code is the capability)
	s.mux.HandleFunc("GET /go", s.handleGoPage)
	s.mux.HandleFunc("POST /go", s.handleGoRedeem)
	s.mux.HandleFunc("GET /go/{code}", s.handleGoRedeem)

	// OPDS 1.2 feed (HTTP Basic Auth for PocketBook / KOReader)
	s.mux.HandleFunc("GET /opds", s.handleOPDS)
	s.mux.HandleFunc("GET /opds/download/{id}", s.handleOPDSDownload)

	// Authenticated app routes
	s.mux.HandleFunc("GET /{$}", s.requireAuth(s.handleLibrary))
	s.mux.HandleFunc("GET /upload", s.requireAuth(s.handleUploadPage))
	s.mux.HandleFunc("POST /upload", s.requireAuth(s.handleUploadSubmit))
	s.mux.HandleFunc("GET /books/{id}", s.requireAuth(s.handleBookDetail))
	s.mux.HandleFunc("POST /books/{id}/edit", s.requireAuth(s.handleBookEdit))
	s.mux.HandleFunc("POST /books/{id}/delete", s.requireAuth(s.handleBookDelete))
	s.mux.HandleFunc("GET /books/{id}/download", s.requireAuth(s.handleBookDownload))
	s.mux.HandleFunc("GET /books/{id}/cover", s.requireAuth(s.handleBookCover))
	s.mux.HandleFunc("POST /books/{id}/send-email", s.requireAuth(s.handleSendEmail))
	s.mux.HandleFunc("POST /books/{id}/tolino-code", s.requireAuth(s.handleCreateTolinoCode))
	s.mux.HandleFunc("GET /settings", s.requireAuth(s.handleSettingsPage))
	s.mux.HandleFunc("POST /settings", s.requireAuth(s.handleSettingsSubmit))
	s.mux.HandleFunc("POST /settings/reading-style", s.requireAuth(s.handleReadingStyleSubmit))
	s.mux.HandleFunc("POST /settings/opds-token", s.requireAuth(s.handleRotateOPDSToken))
	s.mux.HandleFunc("GET /invites", s.requireAuth(s.handleInvitesPage))
	s.mux.HandleFunc("POST /invites", s.requireAuth(s.handleCreateInvite))
	s.mux.HandleFunc("POST /invites/{code}/delete", s.requireAuth(s.handleDeleteInvite))
}

type viewData struct {
	Title          string
	User           *db.User
	EInk           bool
	Flash          string
	FlashType      string // "ok" or "err"
	SMTPConfigured bool
	SMTPFrom       string
	BaseURL        string
	CanInvite      bool
	Data           any
}

func (s *Server) isEInk(r *http.Request) bool {
	if c, err := r.Cookie(einkCookieName); err == nil && c.Value == "1" {
		return true
	}
	ua := strings.ToLower(r.UserAgent())
	return strings.Contains(ua, "tolino") || strings.Contains(ua, "pocketbook") || strings.Contains(ua, "kindle")
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, page string, vd viewData) {
	vd.EInk = s.isEInk(r)
	vd.SMTPConfigured = s.mailer.Configured()
	vd.SMTPFrom = s.mailer.FromAddress()
	vd.BaseURL = s.baseURL(r)
	if vd.User != nil {
		vd.CanInvite = vd.User.IsAdmin || s.cfg.AllowMemberInvites
	}
	if vd.Flash == "" {
		if msg := r.URL.Query().Get("msg"); msg != "" {
			vd.Flash = msg
			vd.FlashType = "ok"
		} else if errMsg := r.URL.Query().Get("err"); errMsg != "" {
			vd.Flash = errMsg
			vd.FlashType = "err"
		}
	}
	t, ok := s.tmpls[page]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.Execute(w, vd); err != nil {
		log.Printf("template %s error: %v", page, err)
	}
}

func (s *Server) baseURL(r *http.Request) string {
	if s.cfg.BaseURL != "" && s.cfg.BaseURL != "http://localhost:8080" {
		return s.cfg.BaseURL
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	if r.Host != "" {
		return scheme + "://" + r.Host
	}
	return s.cfg.BaseURL
}

func (s *Server) currentUser(r *http.Request) (*db.User, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return nil, false
	}
	u, err := s.store.GetSessionUser(c.Value)
	if err != nil {
		return nil, false
	}
	return &u, true
}

func (s *Server) requireAuth(next func(http.ResponseWriter, *http.Request, db.User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n, err := s.store.UserCount()
		if err == nil && n == 0 {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		u, ok := s.currentUser(r)
		if !ok {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r, *u)
	}
}

func (s *Server) setSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	token, err := s.store.CreateSession(userID, sessionTTL)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

// --- Setup & Auth Handlers ---

func (s *Server) handleSetupPage(w http.ResponseWriter, r *http.Request) {
	if n, _ := s.store.UserCount(); n > 0 {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.render(w, r, "setup.html", viewData{Title: "Setup Bookshelf"})
}

func (s *Server) handleSetupSubmit(w http.ResponseWriter, r *http.Request) {
	if n, _ := s.store.UserCount(); n > 0 {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	email := strings.TrimSpace(r.FormValue("email"))
	deviceType := r.FormValue("device_type")
	deviceEmail := strings.TrimSpace(r.FormValue("device_email"))

	if name == "" || !strings.Contains(email, "@") {
		s.render(w, r, "setup.html", viewData{
			Title:     "Setup Bookshelf",
			Flash:     "Please enter your name and a valid email address.",
			FlashType: "err",
		})
		return
	}

	u, err := s.store.CreateUser(name, email, true, deviceType, deviceEmail)
	if err != nil {
		s.render(w, r, "setup.html", viewData{
			Title:     "Setup Bookshelf",
			Flash:     "Could not create account: " + err.Error(),
			FlashType: "err",
		})
		return
	}
	_ = s.setSession(w, r, u.ID)
	http.Redirect(w, r, "/?msg="+url.QueryEscape("Welcome! Your bookshelf is ready."), http.StatusSeeOther)
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if n, _ := s.store.UserCount(); n == 0 {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	if _, ok := s.currentUser(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, r, "login.html", viewData{Title: "Sign In"})
}

func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	if !strings.Contains(email, "@") {
		s.render(w, r, "login.html", viewData{
			Title:     "Sign In",
			Flash:     "Please enter a valid email address.",
			FlashType: "err",
		})
		return
	}

	if u, err := s.store.GetUserByEmail(email); err == nil {
		lt, err := s.store.CreateLoginToken(u.ID, loginTokenTTL)
		if err == nil {
			magicLink := s.baseURL(r) + "/login/magic/" + lt.Token
			if s.mailer.Configured() {
				if err := s.mailer.SendLoginEmail(u.Email, u.Name, lt.Code, magicLink); err != nil {
					log.Printf("send login email to %s failed: %v", u.Email, err)
					s.render(w, r, "login.html", viewData{
						Title:     "Sign In",
						Flash:     "Could not send sign-in email. Please try again later.",
						FlashType: "err",
					})
					return
				}
			} else {
				log.Printf("[DEV LOGIN] email=%s code=%s magic_link=%s", u.Email, lt.Code, magicLink)
			}
		}
	}

	http.Redirect(w, r, "/login/verify?email="+url.QueryEscape(email), http.StatusSeeOther)
}

func (s *Server) handleLoginVerifyPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentUser(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, r, "login_verify.html", viewData{
		Title: "Enter Sign-In Code",
		Data: map[string]any{
			"Email": r.URL.Query().Get("email"),
		},
	})
}

func (s *Server) handleLoginVerifySubmit(w http.ResponseWriter, r *http.Request) {
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	code := strings.TrimSpace(r.FormValue("code"))

	u, err := s.store.VerifyLoginCode(email, code)
	if err != nil {
		s.render(w, r, "login_verify.html", viewData{
			Title:     "Enter Sign-In Code",
			Flash:     "Invalid or expired code. Request a new one if needed.",
			FlashType: "err",
			Data: map[string]any{
				"Email": email,
			},
		})
		return
	}
	if err := s.setSession(w, r, u.ID); err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleLoginMagic(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	u, err := s.store.VerifyLoginToken(token)
	if err != nil {
		http.Redirect(w, r, "/login?err="+url.QueryEscape("Sign-in link is invalid or expired. Request a new one below."), http.StatusSeeOther)
		return
	}
	if err := s.setSession(w, r, u.ID); err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		_ = s.store.DeleteSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) handleInviteAcceptPage(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	inv, err := s.store.GetInvite(code)
	if err != nil || inv.UsedBy.Valid || time.Now().UTC().After(inv.ExpiresAt) {
		s.render(w, r, "login.html", viewData{
			Title:     "Invalid Invite",
			Flash:     "This invite link is invalid, expired, or has already been used.",
			FlashType: "err",
		})
		return
	}
	s.render(w, r, "invite_accept.html", viewData{
		Title: "Join Bookshelf",
		Data:  inv,
	})
}

func (s *Server) handleInviteAcceptSubmit(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	inv, err := s.store.GetInvite(code)
	if err != nil || inv.UsedBy.Valid || time.Now().UTC().After(inv.ExpiresAt) {
		http.Redirect(w, r, "/login?err="+url.QueryEscape("Invite link is invalid or expired."), http.StatusSeeOther)
		return
	}

	name := strings.TrimSpace(r.FormValue("name"))
	email := strings.TrimSpace(r.FormValue("email"))
	deviceType := r.FormValue("device_type")
	deviceEmail := strings.TrimSpace(r.FormValue("device_email"))

	if name == "" || !strings.Contains(email, "@") {
		s.render(w, r, "invite_accept.html", viewData{
			Title:     "Join Bookshelf",
			Flash:     "Please enter your name and a valid email address.",
			FlashType: "err",
			Data:      inv,
		})
		return
	}

	u, err := s.store.CreateUser(name, email, false, deviceType, deviceEmail)
	if err != nil {
		msg := "Could not create account."
		if errors.Is(err, db.ErrDuplicate) {
			msg = "An account with that email already exists."
		}
		s.render(w, r, "invite_accept.html", viewData{
			Title:     "Join Bookshelf",
			Flash:     msg,
			FlashType: "err",
			Data:      inv,
		})
		return
	}
	_ = s.store.MarkInviteUsed(code, u.ID)
	_ = s.setSession(w, r, u.ID)
	http.Redirect(w, r, "/?msg="+url.QueryEscape("Welcome to Bookshelf!"), http.StatusSeeOther)
}

// --- Library & Book Handlers ---

func (s *Server) handleLibrary(w http.ResponseWriter, r *http.Request, u db.User) {
	q := r.URL.Query().Get("q")
	books, err := s.store.ListBooks(q)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	s.render(w, r, "library.html", viewData{
		Title: "Library",
		User:  &u,
		Data: map[string]any{
			"Books": books,
			"Query": q,
			"Code":  r.URL.Query().Get("code"),
			"Book":  r.URL.Query().Get("book"),
		},
	})
}

func (s *Server) handleUploadPage(w http.ResponseWriter, r *http.Request, u db.User) {
	s.render(w, r, "upload.html", viewData{
		Title: "Upload EPUBs",
		User:  &u,
	})
}

func (s *Server) handleUploadSubmit(w http.ResponseWriter, r *http.Request, u db.User) {
	maxBytes := s.cfg.MaxUploadMB << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+10<<20)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Redirect(w, r, "/upload?err="+url.QueryEscape("Upload too large or invalid form."), http.StatusSeeOther)
		return
	}

	files := r.MultipartForm.File["files"]
	if len(files) == 0 {
		http.Redirect(w, r, "/upload?err="+url.QueryEscape("Please select at least one .epub file."), http.StatusSeeOther)
		return
	}

	var uploaded, skipped int
	var lastErr string

	for _, fh := range files {
		if !strings.HasSuffix(strings.ToLower(fh.Filename), ".epub") {
			lastErr = fmt.Sprintf("%s is not an .epub file", fh.Filename)
			skipped++
			continue
		}

		src, err := fh.Open()
		if err != nil {
			lastErr = err.Error()
			skipped++
			continue
		}

		tmpFile, err := os.CreateTemp(filepath.Join(s.cfg.DataDir, "books"), "upload-*.epub")
		if err != nil {
			src.Close()
			lastErr = err.Error()
			skipped++
			continue
		}
		tmpPath := tmpFile.Name()

		hasher := sha256.New()
		written, err := io.Copy(io.MultiWriter(tmpFile, hasher), src)
		src.Close()
		tmpFile.Close()
		if err != nil {
			os.Remove(tmpPath)
			lastErr = err.Error()
			skipped++
			continue
		}

		sum := hex.EncodeToString(hasher.Sum(nil))
		meta, err := epub.Parse(tmpPath)
		if err != nil {
			os.Remove(tmpPath)
			lastErr = fmt.Sprintf("%s: %v", fh.Filename, err)
			skipped++
			continue
		}

		title := meta.Title
		if title == "" {
			title = strings.TrimSuffix(fh.Filename, filepath.Ext(fh.Filename))
		}

		finalRel := filepath.Join("books", sum+".epub")
		finalAbs := filepath.Join(s.cfg.DataDir, finalRel)
		if err := os.Rename(tmpPath, finalAbs); err != nil {
			os.Remove(tmpPath)
			lastErr = err.Error()
			skipped++
			continue
		}

		coverRel := ""
		if len(meta.CoverData) > 0 {
			coverRel = filepath.Join("covers", sum+meta.CoverExt)
			_ = os.WriteFile(filepath.Join(s.cfg.DataDir, coverRel), meta.CoverData, 0o644)
		}

		_, err = s.store.CreateBook(db.Book{
			Title:       title,
			Author:      meta.Author,
			Description: meta.Description,
			Language:    meta.Language,
			FilePath:    finalRel,
			CoverPath:   coverRel,
			FileSize:    written,
			SHA256:      sum,
			UploadedBy:  u.ID,
		})
		if err != nil {
			if errors.Is(err, db.ErrDuplicate) {
				lastErr = fmt.Sprintf("%q is already in the library", title)
			} else {
				os.Remove(finalAbs)
				lastErr = err.Error()
			}
			skipped++
			continue
		}
		uploaded++
	}

	if uploaded > 0 && skipped == 0 {
		msg := fmt.Sprintf("Uploaded %d book(s).", uploaded)
		http.Redirect(w, r, "/?msg="+url.QueryEscape(msg), http.StatusSeeOther)
		return
	}
	if uploaded > 0 && skipped > 0 {
		msg := fmt.Sprintf("Uploaded %d book(s); skipped %d (%s).", uploaded, skipped, lastErr)
		http.Redirect(w, r, "/?msg="+url.QueryEscape(msg), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/upload?err="+url.QueryEscape(lastErr), http.StatusSeeOther)
}

func (s *Server) handleBookDetail(w http.ResponseWriter, r *http.Request, u db.User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.store.GetBook(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	style, err := s.store.ReadingStyle(u.ID)
	if err != nil {
		log.Printf("load reading style of user %d: %v", u.ID, err)
	}
	s.render(w, r, "book.html", viewData{
		Title: b.Title,
		User:  &u,
		Data: map[string]any{
			"Book":    b,
			"CanEdit": u.IsAdmin || b.UploadedBy == u.ID,
			"Code":    r.URL.Query().Get("code"),
			"Styled":  !style.IsZero(),
		},
	})
}

func (s *Server) handleBookEdit(w http.ResponseWriter, r *http.Request, u db.User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.store.GetBook(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !u.IsAdmin && b.UploadedBy != u.ID {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	if title == "" {
		title = b.Title
	}
	if err := s.store.UpdateBook(id, title, r.FormValue("author"), r.FormValue("description")); err != nil {
		http.Redirect(w, r, fmt.Sprintf("/books/%d?err=%s", id, url.QueryEscape("Could not update book.")), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/books/%d?msg=%s", id, url.QueryEscape("Book details updated.")), http.StatusSeeOther)
}

func (s *Server) handleBookDelete(w http.ResponseWriter, r *http.Request, u db.User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.store.GetBook(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !u.IsAdmin && b.UploadedBy != u.ID {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	_ = os.Remove(filepath.Join(s.cfg.DataDir, b.FilePath))
	if b.CoverPath != "" {
		_ = os.Remove(filepath.Join(s.cfg.DataDir, b.CoverPath))
	}
	_ = s.store.DeleteBook(id)
	http.Redirect(w, r, "/?msg="+url.QueryEscape("Deleted \""+b.Title+"\"."), http.StatusSeeOther)
}

func (s *Server) handleBookDownload(w http.ResponseWriter, r *http.Request, u db.User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.store.GetBook(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("original") == "1" {
		s.serveFile(w, r, b, filepath.Join(s.cfg.DataDir, b.FilePath))
		return
	}
	s.serveEPUB(w, r, b, u.ID)
}

// serveEPUB delivers a book in the reading style of the given user.
func (s *Server) serveEPUB(w http.ResponseWriter, r *http.Request, b db.Book, styleUserID int64) {
	absPath, _, cleanup := s.exportBook(b, styleUserID)
	defer cleanup()
	s.serveFile(w, r, b, absPath)
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, b db.Book, absPath string) {
	filename := mailer.SafeFilename(b.Title)
	w.Header().Set("Content-Type", "application/epub+zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, filename))
	http.ServeFile(w, r, absPath)
}

// exportBook returns the path of the book formatted in the user's reading style.
// If the book cannot be restyled, it returns the original and sets fallback.
// The caller must call cleanup when it is done with the file.
func (s *Server) exportBook(b db.Book, userID int64) (absPath string, fallback bool, cleanup func()) {
	original := filepath.Join(s.cfg.DataDir, b.FilePath)
	noop := func() {}

	style, err := s.store.ReadingStyle(userID)
	if err != nil {
		log.Printf("load reading style of user %d: %v", userID, err)
		return original, true, noop
	}
	if style.IsZero() {
		return original, false, noop
	}

	tmp, err := os.CreateTemp(filepath.Join(s.cfg.DataDir, "books"), "export-*.epub")
	if err != nil {
		log.Printf("create export file: %v", err)
		return original, true, noop
	}
	remove := func() { _ = os.Remove(tmp.Name()) }
	err = epub.Restyle(tmp, original, style)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		remove()
		log.Printf("restyle book %d, delivering original: %v", b.ID, err)
		return original, true, noop
	}
	return tmp.Name(), false, remove
}

func (s *Server) handleBookCover(w http.ResponseWriter, r *http.Request, u db.User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.store.GetBook(id)
	if err != nil || b.CoverPath == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeFile(w, r, filepath.Join(s.cfg.DataDir, b.CoverPath))
}

func (s *Server) handleSendEmail(w http.ResponseWriter, r *http.Request, u db.User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.store.GetBook(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	back := r.FormValue("back")
	if !strings.HasPrefix(back, "/") {
		back = fmt.Sprintf("/books/%d", id)
	}

	targetEmail := strings.TrimSpace(r.FormValue("email"))
	if targetEmail == "" {
		targetEmail = u.DeviceEmail
	}
	if targetEmail == "" {
		http.Redirect(w, r, "/settings?err="+url.QueryEscape("Set your PocketBook email address first."), http.StatusSeeOther)
		return
	}

	absPath, fallback, cleanup := s.exportBook(b, u.ID)
	defer cleanup()
	if err := s.mailer.SendEPUB(targetEmail, b.Title, absPath); err != nil {
		log.Printf("send email error: %v", err)
		http.Redirect(w, r, back+"?err="+url.QueryEscape("Email failed: "+err.Error()), http.StatusSeeOther)
		return
	}
	msg := fmt.Sprintf("Sent %q to %s!", b.Title, targetEmail)
	if fallback {
		msg += " Your reading style could not be applied to this book, so it was sent in its original format."
	}
	http.Redirect(w, r, back+"?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) handleCreateTolinoCode(w http.ResponseWriter, r *http.Request, u db.User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.store.GetBook(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	tc, err := s.store.CreateTransferCode(b.ID, u.ID, transferCodeTTL)
	if err != nil {
		http.Redirect(w, r, fmt.Sprintf("/books/%d?err=%s", id, url.QueryEscape("Could not create transfer code.")), http.StatusSeeOther)
		return
	}
	back := r.FormValue("back")
	if back == "/" {
		http.Redirect(w, r, fmt.Sprintf("/?code=%s&book=%s", tc.Code, url.QueryEscape(b.Title)), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/books/%d?code=%s", id, tc.Code), http.StatusSeeOther)
}

// --- Tolino / E-Ink /go Transfer Handlers ---

func (s *Server) handleGoPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "go.html", viewData{
		Title: "Get Book",
	})
}

func (s *Server) handleGoRedeem(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	if code == "" {
		code = r.FormValue("code")
	}
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "" {
		s.render(w, r, "go.html", viewData{
			Title:     "Get Book",
			Flash:     "Please enter the 4-character code.",
			FlashType: "err",
		})
		return
	}
	b, createdBy, err := s.store.RedeemTransferCode(code)
	if err != nil {
		s.render(w, r, "go.html", viewData{
			Title:     "Get Book",
			Flash:     fmt.Sprintf("Code %q not found or expired.", code),
			FlashType: "err",
		})
		return
	}
	s.serveEPUB(w, r, b, createdBy)
}

// --- Settings & Invites Handlers ---

func (s *Server) handleSettingsPage(w http.ResponseWriter, r *http.Request, u db.User) {
	style, err := s.store.ReadingStyle(u.ID)
	if err != nil {
		log.Printf("load reading style of user %d: %v", u.ID, err)
	}
	type styleField struct {
		Name, Label, Value string
		Options            []epub.Option
	}
	s.render(w, r, "settings.html", viewData{
		Title: "Settings",
		User:  &u,
		Data: map[string]any{
			"StyleFields": []styleField{
				{"font", "Font", style.Font, epub.FontOptions},
				{"size", "Text size", style.Size, epub.SizeOptions},
				{"line", "Line spacing", style.Line, epub.LineOptions},
				{"margin", "Side margins", style.Margin, epub.MarginOptions},
				{"align", "Alignment", style.Align, epub.AlignOptions},
			},
		},
	})
}

func (s *Server) handleReadingStyleSubmit(w http.ResponseWriter, r *http.Request, u db.User) {
	style := epub.Style{
		Font:   r.FormValue("font"),
		Size:   r.FormValue("size"),
		Line:   r.FormValue("line"),
		Margin: r.FormValue("margin"),
		Align:  r.FormValue("align"),
	}
	if err := s.store.UpdateReadingStyle(u.ID, style); err != nil {
		http.Redirect(w, r, "/settings?err="+url.QueryEscape("Could not save your reading style."), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape("Reading style saved. It applies to every book you download or send from now on."), http.StatusSeeOther)
}

func (s *Server) handleSettingsSubmit(w http.ResponseWriter, r *http.Request, u db.User) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = u.Name
	}
	deviceType := r.FormValue("device_type")
	if deviceType != "pocketbook" && deviceType != "tolino" && deviceType != "other" {
		deviceType = "pocketbook"
	}
	deviceEmail := strings.TrimSpace(r.FormValue("device_email"))
	if err := s.store.UpdateUserProfile(u.ID, name, deviceType, deviceEmail); err != nil {
		http.Redirect(w, r, "/settings?err="+url.QueryEscape("Could not save settings."), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape("Settings saved."), http.StatusSeeOther)
}

func (s *Server) handleRotateOPDSToken(w http.ResponseWriter, r *http.Request, u db.User) {
	if _, err := s.store.RotateOPDSToken(u.ID); err != nil {
		http.Redirect(w, r, "/settings?err="+url.QueryEscape("Could not generate OPDS token."), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape("New OPDS token generated."), http.StatusSeeOther)
}

func (s *Server) handleInvitesPage(w http.ResponseWriter, r *http.Request, u db.User) {
	if !u.IsAdmin && !s.cfg.AllowMemberInvites {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	invites, err := s.store.ListInvites()
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	users, _ := s.store.ListUsers()
	s.render(w, r, "invites.html", viewData{
		Title: "Friends & Invites",
		User:  &u,
		Data: map[string]any{
			"Invites": invites,
			"Users":   users,
			"NewCode": r.URL.Query().Get("new"),
		},
	})
}

func (s *Server) handleCreateInvite(w http.ResponseWriter, r *http.Request, u db.User) {
	if !u.IsAdmin && !s.cfg.AllowMemberInvites {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	note := strings.TrimSpace(r.FormValue("note"))
	inv, err := s.store.CreateInvite(u.ID, note, inviteTTL)
	if err != nil {
		http.Redirect(w, r, "/invites?err="+url.QueryEscape("Could not create invite."), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/invites?new="+inv.Code+"&msg="+url.QueryEscape("Invite link created!"), http.StatusSeeOther)
}

func (s *Server) handleDeleteInvite(w http.ResponseWriter, r *http.Request, u db.User) {
	if !u.IsAdmin && !s.cfg.AllowMemberInvites {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	_ = s.store.DeleteInvite(r.PathValue("code"))
	http.Redirect(w, r, "/invites?msg="+url.QueryEscape("Invite revoked."), http.StatusSeeOther)
}

// --- OPDS 1.2 Feed (HTTP Basic Auth) ---

func (s *Server) checkBasicAuth(w http.ResponseWriter, r *http.Request) (db.User, bool) {
	email, token, ok := r.BasicAuth()
	if ok && token != "" {
		if u, err := s.store.GetUserByEmail(email); err == nil && u.OPDSToken != "" {
			if subtle.ConstantTimeCompare([]byte(token), []byte(u.OPDSToken)) == 1 {
				return u, true
			}
		}
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="Bookshelf OPDS"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
	return db.User{}, false
}

type opdsFeed struct {
	XMLName xml.Name    `xml:"http://www.w3.org/2005/Atom feed"`
	ID      string      `xml:"id"`
	Title   string      `xml:"title"`
	Updated string      `xml:"updated"`
	Entries []opdsEntry `xml:"entry"`
}

type opdsEntry struct {
	ID      string     `xml:"id"`
	Title   string     `xml:"title"`
	Author  opdsAuthor `xml:"author"`
	Updated string     `xml:"updated"`
	Summary string     `xml:"summary,omitempty"`
	Links   []opdsLink `xml:"link"`
}

type opdsAuthor struct {
	Name string `xml:"name"`
}

type opdsLink struct {
	Rel  string `xml:"rel,attr"`
	Href string `xml:"href,attr"`
	Type string `xml:"type,attr"`
}

func (s *Server) handleOPDS(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.checkBasicAuth(w, r); !ok {
		return
	}
	books, err := s.store.ListBooks(r.URL.Query().Get("q"))
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	feed := opdsFeed{
		ID:      "urn:bookshelf:catalog",
		Title:   "Bookshelf",
		Updated: time.Now().UTC().Format(time.RFC3339),
	}
	for _, b := range books {
		author := b.Author
		if author == "" {
			author = "Unknown"
		}
		feed.Entries = append(feed.Entries, opdsEntry{
			ID:      fmt.Sprintf("urn:bookshelf:book:%d", b.ID),
			Title:   b.Title,
			Author:  opdsAuthor{Name: author},
			Updated: b.CreatedAt.UTC().Format(time.RFC3339),
			Summary: b.Description,
			Links: []opdsLink{
				{
					Rel:  "http://opds-spec.org/acquisition",
					Href: fmt.Sprintf("/opds/download/%d", b.ID),
					Type: "application/epub+zip",
				},
			},
		})
	}
	w.Header().Set("Content-Type", "application/atom+xml;profile=opds-catalog;kind=acquisition;charset=utf-8")
	_, _ = w.Write([]byte(xml.Header))
	_ = xml.NewEncoder(w).Encode(feed)
}

func (s *Server) handleOPDSDownload(w http.ResponseWriter, r *http.Request) {
	u, ok := s.checkBasicAuth(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.store.GetBook(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.serveEPUB(w, r, b, u.ID)
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

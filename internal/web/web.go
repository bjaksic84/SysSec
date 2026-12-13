// Package web renders Glas's HTML pages and serves its static files, all
// embedded in the binary (spec section 2): html/template pages sharing one
// layout, one CSS file with --accent, and no inline scripts or styles, so the
// CSP from spec section 7 holds.
package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"
)

//go:embed templates/*.html static/*
var files embed.FS

const (
	// A URL with the current content hash never changes, so it's cached for
	// a year. Any other URL revalidates: during a rollout a page from the
	// other version may reach this replica, and must not pin its CSS.
	cacheImmutable  = "public, max-age=31536000, immutable"
	cacheRevalidate = "no-cache"
)

// pages lists the templates in templates/ that render a whole page.
var pages = []string{"home", "notfound", "login", "host", "room", "poll", "participant", "present"}

var hexColour = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// Options configure the pages.
type Options struct {
	Version  string
	Hostname string
	Accent   string // version.Accent, as #rrggbb
	Logger   *slog.Logger
}

// Pages renders the HTML pages and serves the static files.
type Pages struct {
	opts   Options
	tmpl   map[string]*template.Template
	assets map[string]asset
}

type asset struct {
	body        []byte
	hash        string
	contentType string
}

type pageData struct {
	Version string
	Host    string
	Accent  string
	User    *User // nil when signed out
	Page    any   // the page's own data, such as LoginPage
}

// User is what the layout shows of the signed-in user.
type User struct {
	Name string
}

// LoginPage is the data of the login page.
type LoginPage struct {
	Email string // kept after a failed attempt; the password never is
	Error string
}

// HomePage is the data of the start page after a refused join: the code as
// it was typed, and why.
type HomePage struct {
	Code, Error string
}

// ParticipantPage is a room's page for a student (spec section 2's
// participant view), built from the room's snapshot.
type ParticipantPage struct {
	Room  RoomView
	Ended bool      // the room is closed: "This lecture has ended"
	Live  bool      // the room is open: the page reloads every 5 s while no ballot form shows (D-151)
	Vote  *VoteForm // the open poll's form, until this participant votes
	Shown *PollRow  // the snapshot's poll, with the results this participant may see
	Mine  string    // their choices, "Joule and Watt", once they voted
	Note  string    // why the results aren't shown
	Error string
}

// PresentPage is the presenter view (D-105): the join code and link, and the
// poll as the room sees it, from a visitor's snapshot.
type PresentPage struct {
	Room    RoomView
	JoinURL string
	Ended   bool     // the room is closed
	Live    bool     // the room is open: the page reloads every 3 s (D-151)
	Shown   *PollRow // the snapshot's poll, with the results participants may see
	Note    string   // why the results aren't shown
}

// VoteForm is the open poll as a form: radio buttons for a single-choice
// poll, check boxes for a multi-choice one.
type VoteForm struct {
	PollID, Question string
	Multi            bool
	MaxChoices       int
	Options          []VoteOption
}

// VoteOption is one option, ticked again after a refused ballot.
type VoteOption struct {
	ID, Label string
	Checked   bool
}

// RoomsPage is the data of /host, the rooms list.
type RoomsPage struct {
	Rooms     []RoomRow // open and closed, newest first
	Archived  []RoomRow
	ShowOwner bool   // admins see every room, with its owner
	Title     string // kept after a refused "new room" form
	Error     string
}

// RoomRow is one room in the list.
type RoomRow struct {
	ID, Title, Code, Status, Owner, Created string
}

// RoomPage is the data of a room's panel.
type RoomPage struct {
	Room         RoomView
	JoinURL      string
	Polls        []PollRow // in order
	Participants int64     // joined, beside the voters (spec section 7)
	OpenQuestion string    // the open poll's question, for the confirmation, or ""
	OpenNumber   int       // and its number
	Draft        PollForm  // the "New poll" form, kept after a refused form
	Error        string
}

// PollRow is a poll on the room panel or its own page.
type PollRow struct {
	ID, Question, Kind, Status, Visibility string
	Number                                 int // its place in the room's order, from 1
	MaxChoices                             int
	Voters                                 int64
	Results                                []ResultRow // nil for a draft
	First, Last                            bool        // for the move buttons
}

// ResultRow is one option's result: its count, and its share of the voters
// in whole percent.
type ResultRow struct {
	Label          string
	Count, Percent int64
}

// PollForm is what the poll editor shows: ten option fields, filled from
// the start.
type PollForm struct {
	Question, Kind, Visibility string
	MaxChoices                 int
	Options                    []string
}

// NewPollForm fills a form with a poll's text, padded to ten option fields.
func NewPollForm(question, kind, visibility string, maxChoices int, options []string) PollForm {
	f := PollForm{Question: question, Kind: kind, Visibility: visibility, MaxChoices: max(maxChoices, 2)}
	f.Options = append(f.Options, options...)
	for len(f.Options) < 10 {
		f.Options = append(f.Options, "")
	}
	return f
}

// PollPage is the data of a poll's page: the editor for a draft in an open
// room, read only otherwise.
type PollPage struct {
	Room     RoomView
	Poll     PollRow
	Draft    PollForm
	Editable bool
	Error    string
}

// RoomView is a room as its panel shows it.
type RoomView struct {
	ID, Title, Code, Status string
	Open, Archived          bool
}

// New parses every template and loads every static file, so a broken
// template stops glas serve at start rather than on a request.
func New(opts Options) (*Pages, error) {
	if opts.Logger == nil {
		return nil, errors.New("web: Options.Logger is required")
	}
	// The accent is written into CSS, so it must be a colour and nothing more.
	if !hexColour.MatchString(opts.Accent) {
		return nil, fmt.Errorf("web: accent %q is not a #rrggbb colour", opts.Accent)
	}
	p := &Pages{opts: opts, tmpl: map[string]*template.Template{}, assets: map[string]asset{}}
	if err := p.loadAssets(); err != nil {
		return nil, err
	}
	if err := p.loadTemplates(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Pages) loadAssets() error {
	entries, err := fs.ReadDir(files, "static")
	if err != nil {
		return fmt.Errorf("web: read static: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		body, err := fs.ReadFile(files, "static/"+e.Name())
		if err != nil {
			return fmt.Errorf("web: read static/%s: %w", e.Name(), err)
		}
		if e.Name() == "glas.css" {
			body = append([]byte(":root { --accent: "+p.opts.Accent+"; }\n"), body...)
		}
		sum := sha256.Sum256(body)
		contentType := mime.TypeByExtension(path.Ext(e.Name()))
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		p.assets[e.Name()] = asset{body: body, hash: hex.EncodeToString(sum[:6]), contentType: contentType}
	}
	if _, ok := p.assets["glas.css"]; !ok {
		return errors.New("web: static/glas.css is missing")
	}
	return nil
}

func (p *Pages) loadTemplates() error {
	layout, err := template.New("layout.html").
		Funcs(template.FuncMap{"asset": p.assetURL}).
		ParseFS(files, "templates/layout.html")
	if err != nil {
		return fmt.Errorf("web: parse layout: %w", err)
	}
	for _, name := range pages {
		t, err := layout.Clone()
		if err != nil {
			return fmt.Errorf("web: clone layout for %s: %w", name, err)
		}
		if t, err = t.ParseFS(files, "templates/partials.html", "templates/"+name+".html"); err != nil {
			return fmt.Errorf("web: parse %s: %w", name, err)
		}
		p.tmpl[name] = t
	}
	return nil
}

// assetURL is the template function {{asset "glas.css"}}: the file's URL with
// its content hash.
func (p *Pages) assetURL(name string) (string, error) {
	a, ok := p.assets[name]
	if !ok {
		return "", fmt.Errorf("web: unknown asset %q", name)
	}
	return "/static/" + name + "?v=" + a.hash, nil
}

// Home serves the start page with the join form.
func (p *Pages) Home() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.Render(w, r, http.StatusOK, "home", nil, nil)
	})
}

// NotFound serves the 404 page.
func (p *Pages) NotFound() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.Render(w, r, http.StatusNotFound, "notfound", nil, nil)
	})
}

// Static serves the embedded files under /static/. There are no directory
// listings and no subdirectories.
func (p *Pages) Static() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/static/")
		a, ok := p.assets[name]
		if !ok {
			p.Render(w, r, http.StatusNotFound, "notfound", nil, nil)
			return
		}
		cache := cacheRevalidate
		if r.URL.Query().Get("v") == a.hash {
			cache = cacheImmutable
		}
		h := w.Header()
		h.Set("Content-Type", a.contentType)
		h.Set("Cache-Control", cache)
		h.Set("ETag", `"`+a.hash+`"`)
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(a.body))
	})
}

// Render writes a page from pages with the given status. user is the
// signed-in user, or nil; data is the page's own, such as LoginPage. The page
// is executed into a buffer first, so a template error becomes a clean 500
// instead of half a page.
func (p *Pages) Render(w http.ResponseWriter, r *http.Request, status int, page string, user *User, data any) {
	if _, ok := p.tmpl[page]; !ok {
		p.opts.Logger.ErrorContext(r.Context(), "render", "page", page, "error", "no such page")
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	layout := pageData{Version: p.opts.Version, Host: p.opts.Hostname, Accent: p.opts.Accent, User: user, Page: data}
	if err := p.tmpl[page].ExecuteTemplate(&buf, "layout", layout); err != nil {
		p.opts.Logger.ErrorContext(r.Context(), "render", "page", page, "error", err.Error())
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// Pages carry the version and host in the footer; caching them would
	// show the wrong one after a rollout. A signed-in page is never stored,
	// so the Back button after a logout shows nothing. A handler's own
	// Cache-Control, set before Render, is kept.
	switch {
	case h.Get("Cache-Control") != "":
	case user != nil:
		h.Set("Cache-Control", "no-store")
	default:
		h.Set("Cache-Control", cacheRevalidate)
	}
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// Package web serves the portal: server-rendered pages, htmx partials, an SSE
// log stream and the RCON console.
package web

import (
	"bufio"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Gustavo-DMS/mc-controller/internal/config"
	"github.com/Gustavo-DMS/mc-controller/internal/mcping"
	"github.com/Gustavo-DMS/mc-controller/internal/rcon"
	"github.com/Gustavo-DMS/mc-controller/internal/servers"
)

//go:embed templates/*.html
var templatesFS embed.FS

//go:embed static
var staticFS embed.FS

type App struct {
	cfg   config.Config
	mgr   *servers.Manager
	log   *slog.Logger
	pages map[string]*template.Template
}

func New(cfg config.Config, mgr *servers.Manager, log *slog.Logger) (*App, error) {
	funcs := template.FuncMap{
		"ago": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			d := time.Since(t)
			switch {
			case d < time.Hour:
				return fmt.Sprintf("%d min ago", int(d.Minutes()))
			case d < 48*time.Hour:
				return fmt.Sprintf("%d h ago", int(d.Hours()))
			}
			return fmt.Sprintf("%d days ago", int(d.Hours()/24))
		},
	}
	base, err := template.New("").Funcs(funcs).ParseFS(templatesFS, "templates/layout.html", "templates/partials.html")
	if err != nil {
		return nil, err
	}
	a := &App{cfg: cfg, mgr: mgr, log: log, pages: map[string]*template.Template{}}
	for _, page := range []string{"index", "detail"} {
		t, err := template.Must(base.Clone()).ParseFS(templatesFS, "templates/"+page+".html")
		if err != nil {
			return nil, err
		}
		a.pages[page] = t
	}
	return a, nil
}

func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheFor(time.Hour, http.FileServerFS(static))))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })

	mux.HandleFunc("GET /{$}", a.index)
	mux.HandleFunc("GET /servers", a.serverList)
	mux.HandleFunc("POST /servers", a.create)
	mux.HandleFunc("GET /s/{name}", a.detail)
	mux.HandleFunc("GET /s/{name}/status", a.status)
	mux.HandleFunc("POST /s/{name}/start", a.scale(1))
	mux.HandleFunc("POST /s/{name}/stop", a.scale(0))
	mux.HandleFunc("DELETE /s/{name}", a.delete)
	mux.HandleFunc("GET /s/{name}/logs", a.logs)
	mux.HandleFunc("POST /s/{name}/console", a.console)
	mux.HandleFunc("POST /s/{name}/mods", a.mods)
	return securityHeaders(a.authenticate(mux))
}

// ---------------------------------------------------------------- auth

type User struct {
	Name  string
	Admin bool
}

type ctxKey struct{}

func userFrom(r *http.Request) User { return r.Context().Value(ctxKey{}).(User) }

// authenticate trusts Authelia's forward-auth headers. That is only safe
// because the portal is reachable through Traefik alone (NetworkPolicy in the
// infra repo), and Traefik overwrites these headers with Authelia's answer.
func (a *App) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		u := User{Name: r.Header.Get("Remote-User")}
		for _, g := range strings.Split(r.Header.Get("Remote-Groups"), ",") {
			if strings.TrimSpace(g) == a.cfg.AdminGroup {
				u.Admin = true
			}
		}
		if u.Name == "" && a.cfg.DevUser != "" {
			u = User{Name: a.cfg.DevUser, Admin: true}
		}
		if u.Name == "" {
			http.Error(w, "not logged in", http.StatusUnauthorized)
			return
		}
		// CSRF: state changes only from htmx, which sends a custom header a
		// cross-site form can't.
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("HX-Request") != "true" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, u)))
	})
}

func canManage(u User, s servers.Server) bool { return u.Admin || s.Owner == u.Name }

// server loads the {name} server, answering 404 if it doesn't exist or isn't
// the user's (no hint that someone else's server exists).
func (a *App) server(w http.ResponseWriter, r *http.Request) (servers.Server, bool) {
	s, err := a.mgr.Get(r.Context(), r.PathValue("name"))
	if errors.Is(err, servers.ErrNotFound) || (err == nil && !canManage(userFrom(r), s)) {
		http.NotFound(w, r)
		return s, false
	}
	if err != nil {
		a.fail(w, r, err)
		return s, false
	}
	return s, true
}

// ---------------------------------------------------------------- pages

type formValues struct {
	Name, Type, Version, Modpack, Java, OpName string
	MemoryGiB                                  int
}

type pageData struct {
	User      User
	Domain    string
	Servers   []servers.Server
	Server    servers.Server
	Quota     servers.Quota
	Types     []servers.TypeInfo
	Memory    []int
	Java      []string
	Form      formValues
	Owned     int
	MaxOwned  int
	CanCreate bool
	Error     string
	// SleepAfter is how long a server stays up with nobody online, e.g. "12 hours".
	SleepAfter string
}

func (a *App) listData(ctx context.Context, u User) (pageData, error) {
	d := pageData{User: u, Domain: a.cfg.Domain, MaxOwned: a.cfg.MaxServersPerUser, SleepAfter: humanDuration(a.cfg.SleepAfter)}
	all, err := a.mgr.List(ctx)
	if err != nil {
		return d, err
	}
	for _, s := range all {
		if s.Owner == u.Name {
			d.Owned++
		}
		if canManage(u, s) {
			d.Servers = append(d.Servers, s)
		}
	}
	d.CanCreate = u.Admin || d.Owned < a.cfg.MaxServersPerUser
	if d.Quota, err = a.mgr.Quota(ctx, a.cfg.QuotaName); err != nil {
		a.log.Warn("read quota", "err", err)
	}
	return d, nil
}

func (a *App) index(w http.ResponseWriter, r *http.Request) {
	d, err := a.listData(r.Context(), userFrom(r))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d.Types = servers.Types
	d.Memory = servers.MemoryOptions(a.cfg.MaxMemoryGiB)
	d.Java = servers.JavaVersions
	d.Form = formValues{Type: string(servers.Vanilla), Version: "LATEST", Java: servers.DefaultJava, MemoryGiB: min(3, a.cfg.MaxMemoryGiB)}
	a.render(w, "index", "layout", d)
}

func (a *App) serverList(w http.ResponseWriter, r *http.Request) {
	d, err := a.listData(r.Context(), userFrom(r))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.render(w, "index", "server-list", d)
}

func (a *App) create(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	if err := r.ParseForm(); err != nil {
		a.flash(w, "Couldn't read the form.")
		return
	}
	mem, _ := strconv.Atoi(r.PostForm.Get("memory"))
	req := servers.Request{
		Name:      r.PostForm.Get("name"),
		Owner:     u.Name,
		Type:      servers.Type(r.PostForm.Get("type")),
		Version:   r.PostForm.Get("version"),
		Modpack:   r.PostForm.Get("modpack"),
		MemoryGiB: mem,
		Java:      r.PostForm.Get("java"),
		OpName:    r.PostForm.Get("opname"),
		ModsText:  r.PostForm.Get("mods"),
	}
	if !u.Admin {
		n, err := a.mgr.CountOwned(r.Context(), u.Name)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		if n >= a.cfg.MaxServersPerUser {
			a.flash(w, fmt.Sprintf("You already have %d servers, the most allowed. Delete one first.", n))
			return
		}
	}
	if err := req.Normalize(a.cfg.MaxMemoryGiB); err != nil {
		a.flashErr(w, r, err)
		return
	}
	if err := a.mgr.Create(r.Context(), &req); err != nil {
		a.flashErr(w, r, err)
		return
	}
	a.log.Info("server created", "user", u.Name, "server", req.Name, "type", req.Type, "version", req.Version, "modpack", req.Modpack, "memory_gib", req.MemoryGiB, "mods", req.Mods)
	// Boot it now: the first start downloads the server or modpack and generates the world.
	if err := a.mgr.Scale(r.Context(), req.Name, 1); err != nil {
		a.log.Warn("first start", "server", req.Name, "err", err)
	}
	w.Header().Set("HX-Redirect", "/s/"+req.Name)
}

func (a *App) detail(w http.ResponseWriter, r *http.Request) {
	s, ok := a.server(w, r)
	if !ok {
		return
	}
	a.withPlayers(&s)
	a.render(w, "detail", "layout", pageData{User: userFrom(r), Domain: a.cfg.Domain, Server: s, SleepAfter: humanDuration(a.cfg.SleepAfter)})
}

func (a *App) status(w http.ResponseWriter, r *http.Request) {
	s, ok := a.server(w, r)
	if !ok {
		return
	}
	a.withPlayers(&s)
	a.render(w, "detail", "status", pageData{User: userFrom(r), Server: s, SleepAfter: humanDuration(a.cfg.SleepAfter)})
}

func (a *App) scale(replicas int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, ok := a.server(w, r)
		if !ok {
			return
		}
		if err := a.mgr.Scale(r.Context(), s.Name, replicas); err != nil {
			a.fail(w, r, err)
			return
		}
		a.log.Info("server scaled", "user", userFrom(r).Name, "server", s.Name, "replicas", replicas)
		a.status(w, r)
	}
}

func (a *App) delete(w http.ResponseWriter, r *http.Request) {
	s, ok := a.server(w, r)
	if !ok {
		return
	}
	if err := a.mgr.Delete(r.Context(), s.Name); err != nil {
		a.fail(w, r, err)
		return
	}
	a.log.Info("server deleted", "user", userFrom(r).Name, "server", s.Name)
	w.Header().Set("HX-Redirect", "/")
}

// logs streams the console as Server-Sent Events. When the server is asleep
// it sends one "asleep" event and closes; EventSource reconnects on its own,
// so the log picks up once the server starts.
func (a *App) logs(w http.ResponseWriter, r *http.Request) {
	s, ok := a.server(w, r)
	if !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")

	stream, err := a.mgr.Logs(r.Context(), s.Name, 300)
	if errors.Is(err, servers.ErrAsleep) {
		fmt.Fprint(w, "retry: 5000\nevent: asleep\ndata: \n\n")
		flusher.Flush()
		return
	}
	if err != nil {
		a.log.Warn("log stream", "server", s.Name, "err", err)
		fmt.Fprint(w, "retry: 5000\nevent: asleep\ndata: \n\n")
		flusher.Flush()
		return
	}
	defer stream.Close()
	fmt.Fprint(w, "retry: 3000\n\n")
	flusher.Flush()
	sc := bufio.NewScanner(stream)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		fmt.Fprintf(w, "data: %s\n\n", strings.ReplaceAll(sc.Text(), "\r", ""))
		flusher.Flush()
	}
}

// mods saves the server's Modrinth mod/plugin list and answers with a short
// message for the form.
func (a *App) mods(w http.ResponseWriter, r *http.Request) {
	s, ok := a.server(w, r)
	if !ok {
		return
	}
	msg := func(text string) { a.render(w, "detail", "mods-msg", text) }
	if !s.SupportsMods() {
		msg("This server type doesn't take mods or plugins.")
		return
	}
	mods, err := servers.ParseMods(r.FormValue("mods"))
	if err != nil {
		var ve *servers.ValidationError
		if errors.As(err, &ve) {
			msg(ve.Msg)
			return
		}
		a.fail(w, r, err)
		return
	}
	if err := a.mgr.SetMods(r.Context(), s.Name, mods); err != nil {
		a.fail(w, r, err)
		return
	}
	a.log.Info("mods set", "user", userFrom(r).Name, "server", s.Name, "mods", mods)
	switch {
	case s.Status == servers.Sleeping:
		msg("Saved. They're installed the next time the server starts.")
	default:
		msg("Saved. The server is restarting to install them.")
	}
}

var colorCodes = regexp.MustCompile(`§.`)

func (a *App) console(w http.ResponseWriter, r *http.Request) {
	s, ok := a.server(w, r)
	if !ok {
		return
	}
	cmd := strings.TrimPrefix(strings.TrimSpace(r.FormValue("command")), "/")
	if cmd == "" {
		return
	}
	out, err := a.runRCON(r.Context(), s, cmd)
	if err != nil {
		out = "error: " + err.Error()
	}
	a.log.Info("console", "user", userFrom(r).Name, "server", s.Name, "command", cmd)
	a.render(w, "detail", "console-line", map[string]string{"Command": cmd, "Output": out})
}

func (a *App) runRCON(ctx context.Context, s servers.Server, cmd string) (string, error) {
	if s.Status != servers.Running {
		return "", errors.New("the server isn't running")
	}
	addr, pass, err := a.mgr.RCON(ctx, s.Name)
	if err != nil {
		return "", err
	}
	out, err := rcon.Run(addr, pass, cmd, 5*time.Second)
	return colorCodes.ReplaceAllString(out, ""), err
}

// withPlayers fills in who's online for running servers. It uses the server
// list ping rather than RCON "list": the server logs every RCON connection,
// and the status box refreshes every few seconds. The ping goes straight to
// the server, not through mc-router, so it doesn't keep an idle server awake.
func (a *App) withPlayers(s *servers.Server) {
	if s.Status != servers.Running {
		return
	}
	st, err := mcping.Ping(a.mgr.GameAddr(s.Name), 2*time.Second)
	if err != nil {
		return
	}
	switch {
	case st.Online == 0:
		s.Players = "Nobody online."
	case len(st.Names) > 0:
		s.Players = fmt.Sprintf("%d of %d online: %s.", st.Online, st.Max, strings.Join(st.Names, ", "))
	default:
		s.Players = fmt.Sprintf("%d of %d online.", st.Online, st.Max)
	}
}

// ---------------------------------------------------------------- helpers

// humanDuration writes 12h as "12 hours", 90m as "1 h 30 min", 15m as "15 minutes".
func humanDuration(d time.Duration) string {
	h, m := int(d.Hours()), int(d.Minutes())%60
	plural := func(n int, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return fmt.Sprintf("%d %ss", n, unit)
	}
	switch {
	case h == 0:
		return plural(m, "minute")
	case m == 0:
		return plural(h, "hour")
	}
	return fmt.Sprintf("%d h %d min", h, m)
}

func (a *App) render(w http.ResponseWriter, page, tmpl string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := a.pages[page].ExecuteTemplate(w, tmpl, data); err != nil {
		a.log.Error("render", "page", page, "template", tmpl, "err", err)
	}
}

// flash shows msg in the page's message area (htmx retargets the swap there).
func (a *App) flash(w http.ResponseWriter, msg string) {
	w.Header().Set("HX-Retarget", "#flash")
	w.Header().Set("HX-Reswap", "innerHTML")
	a.render(w, "index", "flash", msg)
}

func (a *App) flashErr(w http.ResponseWriter, r *http.Request, err error) {
	var ve *servers.ValidationError
	if errors.As(err, &ve) {
		a.flash(w, ve.Msg)
		return
	}
	a.fail(w, r, err)
}

func (a *App) fail(w http.ResponseWriter, r *http.Request, err error) {
	a.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	if r.Header.Get("HX-Request") == "true" {
		a.flash(w, "Something went wrong. Try again, or ask an admin.")
		return
	}
	http.Error(w, "something went wrong", http.StatusInternalServerError)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

func cacheFor(d time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(d.Seconds())))
		next.ServeHTTP(w, r)
	})
}

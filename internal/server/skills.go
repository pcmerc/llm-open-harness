package server

// Skills: users write or import skills, private to them; administrators
// share skills with everyone and install them from GitHub at a pinned
// commit. Skill files are text only and sealed at rest.

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/skills"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/tools"
)

func (s *Server) skillRoutes(a func(m, p string, perm auth.Permission, h http.HandlerFunc) route) []route {
	rs := []route{
		a("GET", "/v1/skills", auth.PermSessionReadOwn, s.listSkills),
		a("POST", "/v1/skills", auth.PermSessionCreate, s.createSkill),
		a("POST", "/v1/skills/import", auth.PermSessionCreate, s.importSkill),
		a("GET", "/v1/skills/{id}", auth.PermSessionReadOwn, s.getSkill),
		a("GET", "/v1/skills/{id}/files", auth.PermSessionReadOwn, s.getSkillFile),
		a("GET", "/v1/skills/{id}/export", auth.PermSessionReadOwn, s.exportSkill),
		a("PATCH", "/v1/skills/{id}", auth.PermSessionReadOwn, s.updateSkill),
		a("DELETE", "/v1/skills/{id}", auth.PermSessionCreate, s.deleteSkill),
		a("POST", "/v1/admin/skills/github/preview", auth.PermUsersManage, s.previewGitHubSkills),
		a("POST", "/v1/admin/skills/github/install", auth.PermUsersManage, s.installGitHubSkills),
	}
	for i := range rs {
		rs[i].h = s.skillsOn(rs[i].h)
	}
	return rs
}

// skillsOn wraps skill handlers: with skills.disabled they answer 404.
func (s *Server) skillsOn(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Cfg.Skills.Disabled {
			writeErr(w, 404, "skills are turned off")
			return
		}
		h(w, r)
	}
}

// setupSkills gives Chat and coding sessions the skills (unless turned
// off) and, with skills.scripts on, a way to run their scripts.
func (s *Server) setupSkills() {
	if s.Cfg.Skills.Disabled || s.Runner == nil {
		return
	}
	catalog := func(uid string) skills.Catalog { return skills.ForUser(s.Store, uid) }
	if c := s.Cfg.Skills.Scripts; c.Enabled && s.Runner.Exec != nil {
		s.skillScripts = &skills.Scripts{Exec: s.Runner.Exec, Timeout: c.Timeout, MaxOutput: s.Cfg.Agent.MaxToolOutputBytes,
			Workdir: filepath.Join(s.Cfg.Sandbox.WorkspaceRoot, ".skill-runs")}
	}
	if s.Runner.Skills == nil {
		s.Runner.Skills, s.Runner.SkillScripts = catalog, s.skillScripts
		if s.Runner.Tools != nil {
			for _, t := range tools.SkillTools(s.skillScripts != nil) {
				s.Runner.Tools.Add(t)
			}
		}
	}
	if s.Chat != nil && s.Chat.Skills == nil {
		s.Chat.Skills, s.Chat.SkillScripts = catalog, s.skillScripts
	}
}

func (s *Server) skillLimits() skills.Limits {
	return skills.Limits{MaxBytes: s.Cfg.Skills.MaxBytes, MaxFiles: s.Cfg.Skills.MaxFiles}
}

// skillView is a skill as the API shows it.
type skillView struct {
	*store.Skill
	Mine bool `json:"mine"`
	// Off: the caller turned this shared skill off for themselves.
	Off bool `json:"off"`
	// Owner is shown to administrators.
	Owner   string `json:"owner,omitempty"`
	Scripts int    `json:"scripts,omitempty"`
	// Team: someone else's skill the caller has through one of their teams.
	Team bool `json:"team,omitempty"`
}

func (s *Server) viewSkill(r *http.Request, sk *store.Skill, off map[string]bool, owners map[string]string) skillView {
	p := principal(r)
	v := skillView{Skill: sk, Mine: sk.UserID == p.User.ID, Off: off[sk.ID]}
	// Others see only shared skills and their teams' (administrators are
	// told about team shares in the skill's Teams list instead).
	v.Team = !v.Mine && !sk.Shared && !p.Can(auth.PermUsersManage)
	if p.Can(auth.PermUsersManage) {
		v.Owner = owners[sk.UserID]
	} else {
		v.SharedBy = ""
	}
	return v
}

func (s *Server) owners(ctx context.Context, admin bool) map[string]string {
	out := map[string]string{}
	if !admin {
		return out
	}
	us, err := s.Store.ListUsers(ctx)
	if err != nil {
		return out
	}
	for _, u := range us {
		out[u.ID] = u.Email
	}
	return out
}

func (s *Server) listSkills(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	admin := p.Can(auth.PermUsersManage)
	scope := store.SkillsOwnAndShared
	if r.URL.Query().Get("all") == "1" && admin {
		scope = store.SkillsAll
	}
	list, err := s.Store.ListSkills(r.Context(), p.User.ID, scope)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	off, err := skills.Off(r.Context(), s.Store, p.User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	owners := s.owners(r.Context(), admin)
	out := make([]skillView, 0, len(list))
	for _, sk := range list {
		out = append(out, s.viewSkill(r, sk, off, owners))
	}
	writeJSON(w, 200, out)
}

// loadSkill loads a skill the caller may see: their own, a shared one, one
// shared with a team they are in, or any for administrators. Anything
// else is a 404.
func (s *Server) loadSkill(w http.ResponseWriter, r *http.Request, withFiles bool) (*store.Skill, bool) {
	sk, err := s.Store.GetSkill(r.Context(), r.PathValue("id"), withFiles)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "skill not found")
		} else {
			s.internal(w, r, err)
		}
		return nil, false
	}
	p := principal(r)
	if sk.UserID != p.User.ID && !sk.Shared && !p.Can(auth.PermUsersManage) {
		team, err := s.Store.IsTeamShared(r.Context(), store.ShareSkill, sk.ID, p.User.ID)
		if err != nil {
			s.internal(w, r, err)
			return nil, false
		}
		if !team {
			writeErr(w, 404, "skill not found")
			return nil, false
		}
	}
	return sk, true
}

// canEdit: owners edit their skills; administrators edit any.
func canEdit(p *auth.Principal, sk *store.Skill) bool {
	return sk.UserID == p.User.ID || p.Can(auth.PermUsersManage)
}

func (s *Server) skillRoom(w http.ResponseWriter, r *http.Request, uid string) bool {
	n, err := s.Store.CountSkills(r.Context(), uid)
	if err != nil {
		s.internal(w, r, err)
		return false
	}
	if n >= s.Cfg.Skills.MaxPerUser {
		writeErr(w, 400, "you have the most skills allowed; delete some first")
		return false
	}
	return true
}

// ownNamed finds the user's own skill called name.
func (s *Server) ownNamed(ctx context.Context, uid, name string) (*store.Skill, error) {
	list, err := s.Store.ListSkills(ctx, uid, store.SkillsOwn)
	if err != nil {
		return nil, err
	}
	for _, sk := range list {
		if sk.Name == name {
			return sk, nil
		}
	}
	return nil, nil
}

func countScripts(files map[string]string) int {
	n := 0
	for p := range files {
		for _, e := range skills.Interpreters() {
			if path.Ext(p) == e {
				n++
			}
		}
	}
	return n
}

func fillSkill(sk *store.Skill, b *skills.Bundle) {
	sk.Name, sk.Description, sk.Files = b.Name, b.Description, b.Files
	sk.Size, sk.FileCount = b.Size(), len(b.Files)
}

type skillInput struct {
	Name         *string `json:"name"`
	Description  *string `json:"description"`
	Instructions *string `json:"instructions"`
	Enabled      *bool   `json:"enabled"`
	Shared       *bool   `json:"shared"`
	Off          *bool   `json:"off"`
}

func (s *Server) createSkill(w http.ResponseWriter, r *http.Request) {
	var in skillInput
	if !readJSON(w, r, &in) {
		return
	}
	if in.Name == nil || in.Description == nil || in.Instructions == nil || in.Shared != nil || in.Off != nil {
		writeErr(w, 400, "name, description and instructions are required")
		return
	}
	uid := principal(r).User.ID
	if !s.skillRoom(w, r, uid) {
		return
	}
	b, err := skills.Parse(map[string]string{skills.MainFile: skills.Compose(*in.Name, *in.Description, *in.Instructions)}, s.skillLimits())
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if dup, err := s.ownNamed(r.Context(), uid, b.Name); err != nil {
		s.internal(w, r, err)
		return
	} else if dup != nil {
		writeErr(w, 409, "you already have a skill named "+b.Name)
		return
	}
	sk := &store.Skill{UserID: uid, Source: store.SkillCreated, Enabled: in.Enabled == nil || *in.Enabled}
	fillSkill(sk, b)
	if err := s.Store.CreateSkill(r.Context(), sk); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "skill.create", sk.ID, map[string]any{"name": sk.Name, "source": sk.Source})
	writeJSON(w, 201, s.viewSkill(r, sk, nil, nil))
}

// importSkill reads a skill from a zip in the request body. ?replace=1
// replaces the caller's own skill of the same name.
func (s *Server) importSkill(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		if isMaxBytes(err) {
			writeErr(w, 413, "the archive is too large")
			return
		}
		writeErr(w, 400, "invalid body")
		return
	}
	im, err := skills.FromZip(data, s.skillLimits())
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	uid := principal(r).User.ID
	existing, err := s.ownNamed(r.Context(), uid, im.Bundle.Name)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if existing != nil && r.URL.Query().Get("replace") != "1" {
		writeErr(w, 409, "you already have a skill named "+im.Bundle.Name)
		return
	}
	sk := existing
	if sk == nil {
		if !s.skillRoom(w, r, uid) {
			return
		}
		sk = &store.Skill{UserID: uid, Enabled: true}
	}
	sk.Source, sk.Origin = store.SkillUpload, ""
	fillSkill(sk, im.Bundle)
	if existing == nil {
		err = s.Store.CreateSkill(r.Context(), sk)
	} else {
		s.unshareOnEdit(r, sk)
		err = s.Store.UpdateSkill(r.Context(), sk)
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "skill.import", sk.ID, map[string]any{"name": sk.Name, "files": sk.FileCount, "bytes": sk.Size,
		"skipped": len(im.Skipped), "replaced": existing != nil})
	writeJSON(w, 201, map[string]any{"skill": s.viewSkill(r, sk, nil, nil), "skipped": orEmpty(im.Skipped)})
}

// unshareOnEdit: a shared skill changed by someone other than an
// administrator stops being shared until an administrator shares it
// again, so nobody can change what everyone's models follow unreviewed.
func (s *Server) unshareOnEdit(r *http.Request, sk *store.Skill) {
	if sk.Shared && !principal(r).Can(auth.PermUsersManage) {
		sk.Shared, sk.SharedBy = false, ""
		s.audit(r, "skill.share", sk.ID, map[string]any{"name": sk.Name, "shared": false, "reason": "edited by its owner"})
	}
}

type skillFileInfo struct {
	Path string `json:"path"`
	Size int    `json:"size"`
}

func (s *Server) getSkill(w http.ResponseWriter, r *http.Request) {
	sk, ok := s.loadSkill(w, r, true)
	if !ok {
		return
	}
	b, err := skills.Parse(sk.Files, skills.Limits{})
	if err != nil {
		s.internal(w, r, err)
		return
	}
	files := make([]skillFileInfo, 0, len(b.Files))
	for _, p := range b.Paths() {
		files = append(files, skillFileInfo{p, len(b.Files[p])})
	}
	off, _ := skills.Off(r.Context(), s.Store, principal(r).User.ID)
	v := s.viewSkill(r, sk, off, s.owners(r.Context(), principal(r).Can(auth.PermUsersManage)))
	v.Scripts = countScripts(sk.Files)
	writeJSON(w, 200, map[string]any{"skill": v, "instructions": b.Body, "files": files})
}

func (s *Server) getSkillFile(w http.ResponseWriter, r *http.Request) {
	sk, ok := s.loadSkill(w, r, true)
	if !ok {
		return
	}
	c, found := sk.Files[r.URL.Query().Get("path")]
	if !found {
		writeErr(w, 404, "file not found")
		return
	}
	writeJSON(w, 200, map[string]string{"path": r.URL.Query().Get("path"), "content": c})
}

// exportSkill downloads a skill as a zip with its folder at the top.
func (s *Server) exportSkill(w http.ResponseWriter, r *http.Request) {
	sk, ok := s.loadSkill(w, r, true)
	if !ok {
		return
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	paths := make([]string, 0, len(sk.Files))
	for p := range sk.Files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: sk.Name + "/" + p, Method: zip.Deflate, Modified: sk.UpdatedAt})
		if err != nil {
			s.internal(w, r, err)
			return
		}
		if _, err := io.WriteString(fw, sk.Files[p]); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	if err := zw.Close(); err != nil {
		s.internal(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+sk.Name+`.zip"`)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) updateSkill(w http.ResponseWriter, r *http.Request) {
	var in skillInput
	if !readJSON(w, r, &in) {
		return
	}
	edits := in.Name != nil || in.Description != nil || in.Instructions != nil
	sk, ok := s.loadSkill(w, r, edits)
	if !ok {
		return
	}
	p := principal(r)
	if in.Off != nil {
		if edits || in.Enabled != nil || in.Shared != nil {
			writeErr(w, 400, "off can't be combined with other changes")
			return
		}
		if err := s.setSkillOff(r.Context(), p.User.ID, sk.ID, *in.Off); err != nil {
			s.internal(w, r, err)
			return
		}
		w.WriteHeader(204)
		return
	}
	if !canEdit(p, sk) {
		writeErr(w, 403, "only the skill's owner or an administrator can change it")
		return
	}
	if in.Shared != nil && !p.Can(auth.PermUsersManage) {
		writeErr(w, 403, "only administrators share skills")
		return
	}
	if edits {
		b, err := skills.Parse(sk.Files, skills.Limits{})
		if err != nil {
			s.internal(w, r, err)
			return
		}
		name, desc, body := b.Name, b.Description, b.Body
		if in.Name != nil {
			name = strings.TrimSpace(*in.Name)
		}
		if in.Description != nil {
			desc = *in.Description
		}
		if in.Instructions != nil {
			body = *in.Instructions
		}
		nb, err := skills.Parse(skills.WithMain(sk.Files, skills.Compose(name, desc, body)), s.skillLimits())
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		if nb.Name != sk.Name {
			if dup, err := s.ownNamed(r.Context(), sk.UserID, nb.Name); err != nil {
				s.internal(w, r, err)
				return
			} else if dup != nil {
				writeErr(w, 409, "a skill named "+nb.Name+" already exists")
				return
			}
		}
		fillSkill(sk, nb)
		s.unshareOnEdit(r, sk)
	}
	if in.Enabled != nil {
		sk.Enabled = *in.Enabled
	}
	if in.Shared != nil && *in.Shared != sk.Shared {
		sk.Shared, sk.SharedBy = *in.Shared, ""
		if sk.Shared {
			sk.SharedBy = p.User.ID
		}
		s.audit(r, "skill.share", sk.ID, map[string]any{"name": sk.Name, "shared": sk.Shared, "owner": sk.UserID})
	}
	if err := s.Store.UpdateSkill(r.Context(), sk); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "skill.update", sk.ID, map[string]any{"name": sk.Name, "content": edits, "enabled": sk.Enabled})
	writeJSON(w, 200, s.viewSkill(r, sk, nil, s.owners(r.Context(), p.Can(auth.PermUsersManage))))
}

// setSkillOff records in the user's preferences that they turned a
// shared skill off (or back on) for themselves.
func (s *Server) setSkillOff(ctx context.Context, uid, id string, off bool) error {
	raw, err := s.Store.GetPrefs(ctx, uid)
	if err != nil {
		return err
	}
	prefs := map[string]any{}
	_ = json.Unmarshal([]byte(raw), &prefs)
	cur, err := skills.Off(ctx, s.Store, uid)
	if err != nil {
		return err
	}
	cur[id] = off
	ids := []string{}
	for k, v := range cur {
		if v {
			ids = append(ids, k)
		}
	}
	slices.Sort(ids)
	if len(ids) > 200 {
		ids = ids[:200]
	}
	prefs[skills.PrefsOff] = ids
	clean, err := json.Marshal(prefs)
	if err != nil {
		return err
	}
	if len(clean) > maxPrefsBytes {
		return errors.New("preferences are full")
	}
	return s.Store.PutPrefs(ctx, uid, string(clean))
}

func (s *Server) deleteSkill(w http.ResponseWriter, r *http.Request) {
	sk, ok := s.loadSkill(w, r, false)
	if !ok {
		return
	}
	if !canEdit(principal(r), sk) {
		writeErr(w, 403, "only the skill's owner or an administrator can delete it")
		return
	}
	if err := s.Store.DeleteSkill(r.Context(), sk.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "skill.delete", sk.ID, map[string]any{"name": sk.Name, "owner": sk.UserID})
	w.WriteHeader(204)
}

// ---------- GitHub installs (administrators) ----------

type githubInput struct {
	Repo   string   `json:"repo"`
	Commit string   `json:"commit"`
	Path   string   `json:"path"`
	Dirs   []string `json:"dirs"`
	// Share makes installed skills available to everyone (default true).
	Share *bool `json:"share"`
}

func (s *Server) github() *skills.GitHub {
	g := s.githubClient
	if g == nil {
		g = &skills.GitHub{}
	}
	cp := *g
	cp.Token = config.Secret(s.Cfg.Skills.GitHub.TokenEnv)
	cp.Limits = skills.TarLimits{MaxBytes: s.Cfg.Skills.GitHub.MaxArchiveBytes}
	return &cp
}

func (s *Server) fetchGitHub(w http.ResponseWriter, r *http.Request, in githubInput) (skills.Repo, []*skills.Import, bool) {
	if s.Cfg.Skills.GitHub.Disabled {
		writeErr(w, 404, "installing skills from GitHub is turned off")
		return skills.Repo{}, nil, false
	}
	repo, err := skills.ParseRepo(in.Repo, in.Commit, in.Path)
	if err != nil {
		writeErr(w, 400, err.Error())
		return repo, nil, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	found, err := s.github().Fetch(ctx, repo, s.skillLimits())
	if err != nil {
		slog.Info("skills: github fetch", "repo", repo.String(), "err", err)
		writeErr(w, 502, err.Error())
		return repo, nil, false
	}
	return repo, found, true
}

type foundSkill struct {
	Dir         string   `json:"dir"`
	Name        string   `json:"name,omitempty"`
	Description string   `json:"description,omitempty"`
	Files       []string `json:"files,omitempty"`
	Size        int64    `json:"size,omitempty"`
	Scripts     int      `json:"scripts,omitempty"`
	Skipped     []string `json:"skipped,omitempty"`
	Error       string   `json:"error,omitempty"`
	// Installed: the caller already has a skill of this name.
	Installed bool `json:"installed"`
}

func (s *Server) foundView(ctx context.Context, uid string, im *skills.Import) foundSkill {
	f := foundSkill{Dir: im.Dir, Skipped: im.Skipped, Error: im.Error}
	if b := im.Bundle; b != nil {
		f.Name, f.Description, f.Files, f.Size, f.Scripts = b.Name, b.Description, b.Paths(), b.Size(), countScripts(b.Files)
		if sk, _ := s.ownNamed(ctx, uid, b.Name); sk != nil {
			f.Installed = true
		}
	}
	return f
}

// previewGitHubSkills lists the skills in a repository folder at a commit,
// so an administrator can review them before installing.
func (s *Server) previewGitHubSkills(w http.ResponseWriter, r *http.Request) {
	var in githubInput
	if !readJSON(w, r, &in) {
		return
	}
	repo, found, ok := s.fetchGitHub(w, r, in)
	if !ok {
		return
	}
	uid := principal(r).User.ID
	out := make([]foundSkill, 0, len(found))
	for _, im := range found {
		out = append(out, s.foundView(r.Context(), uid, im))
	}
	writeJSON(w, 200, map[string]any{"source": repo.String(), "skills": out})
}

// installGitHubSkills installs the chosen folders' skills, owned by the
// administrator and shared unless share is false. A skill of the same
// name the administrator already has is replaced.
func (s *Server) installGitHubSkills(w http.ResponseWriter, r *http.Request) {
	var in githubInput
	if !readJSON(w, r, &in) {
		return
	}
	if len(in.Dirs) == 0 || len(in.Dirs) > 200 {
		writeErr(w, 400, "choose the skills to install (dirs)")
		return
	}
	repo, found, ok := s.fetchGitHub(w, r, in)
	if !ok {
		return
	}
	byDir := map[string]*skills.Import{}
	for _, im := range found {
		byDir[im.Dir] = im
	}
	p := principal(r)
	share := in.Share == nil || *in.Share
	var installed []skillView
	for _, d := range in.Dirs {
		im := byDir[d]
		if im == nil || im.Bundle == nil {
			writeErr(w, 400, "no usable skill in "+d)
			return
		}
	}
	for _, d := range in.Dirs {
		im := byDir[d]
		existing, err := s.ownNamed(r.Context(), p.User.ID, im.Bundle.Name)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		sk := existing
		if sk == nil {
			if !s.skillRoom(w, r, p.User.ID) {
				return
			}
			sk = &store.Skill{UserID: p.User.ID, Enabled: true}
		}
		origin := repo
		origin.Path = d
		sk.Source, sk.Origin = store.SkillGitHub, origin.String()
		fillSkill(sk, im.Bundle)
		sk.Shared, sk.SharedBy = share, ""
		if share {
			sk.SharedBy = p.User.ID
		}
		if existing == nil {
			err = s.Store.CreateSkill(r.Context(), sk)
		} else {
			err = s.Store.UpdateSkill(r.Context(), sk)
		}
		if err != nil {
			s.internal(w, r, err)
			return
		}
		s.audit(r, "skill.install", sk.ID, map[string]any{"name": sk.Name, "origin": sk.Origin, "files": sk.FileCount,
			"scripts": countScripts(sk.Files), "shared": share, "replaced": existing != nil})
		installed = append(installed, s.viewSkill(r, sk, nil, nil))
	}
	writeJSON(w, 201, installed)
}

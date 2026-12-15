package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/schedule"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func (s *Server) loadSchedule(w http.ResponseWriter, r *http.Request, allPerm auth.Permission) (*store.Schedule, bool) {
	return owned(s, w, r, "schedule", allPerm, func(id string) (*store.Schedule, error) { return s.Store.GetSchedule(r.Context(), id) },
		func(x *store.Schedule) string { return x.UserID })
}

type scheduleInput struct {
	Name       *string `json:"name"`
	Cron       *string `json:"cron"`
	Timezone   *string `json:"timezone"`
	Prompt     *string `json:"prompt"`
	Model      *string `json:"model"`
	ProjectID  *string `json:"project_id"`
	SessionID  *string `json:"session_id"`
	OnApproval *string `json:"on_approval"`
	Enabled    *bool   `json:"enabled"`
	// AllowSensitive keeps a prompt the sensitive-data policy warns
	// about: scheduled runs can't ask, so it is asked when saved.
	AllowSensitive bool `json:"allow_sensitive"`
}

// checkSchedulePrompt applies the owner's sensitive-data policy to a new
// or changed prompt.
func (s *Server) checkSchedulePrompt(w http.ResponseWriter, r *http.Request, ownerID string, in scheduleInput) bool {
	if in.Prompt == nil {
		return true
	}
	_, ok := s.guardCheck(w, r, ownerID, in.AllowSensitive, true, guardText{"prompt", *in.Prompt})
	return ok
}

// applySchedule validates in against the schedule's owner and copies it.
func (s *Server) applySchedule(r *http.Request, owner *store.User, x *store.Schedule, in scheduleInput) string {
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = strings.TrimSpace(*v)
		}
	}
	set(&x.Name, in.Name)
	set(&x.Cron, in.Cron)
	set(&x.Timezone, in.Timezone)
	set(&x.Model, in.Model)
	set(&x.ProjectID, in.ProjectID)
	set(&x.SessionID, in.SessionID)
	set(&x.OnApproval, in.OnApproval)
	if in.Prompt != nil {
		x.Prompt = *in.Prompt
	}
	if in.Enabled != nil {
		x.Enabled = *in.Enabled
	}
	if x.Timezone == "" {
		x.Timezone = "UTC"
	}
	if x.OnApproval == "" {
		x.OnApproval = "deny"
	}
	switch {
	case x.Name == "" || !textOK(x.Name, 120):
		return "name is required (max 120 bytes)"
	case strings.TrimSpace(x.Prompt) == "" || !textOK(x.Prompt, 20000):
		return "prompt is required (max 20 KB)"
	case x.OnApproval != "deny" && x.OnApproval != "wait":
		return "on_approval must be deny or wait"
	case len(x.Timezone) > 64:
		return "invalid timezone"
	}
	c, err := schedule.ParseCron(x.Cron)
	if err != nil {
		return err.Error()
	}
	loc, err := time.LoadLocation(x.Timezone)
	if err != nil {
		return "unknown timezone " + x.Timezone
	}
	if gap := c.MinGap(time.Now(), loc); gap > 0 && gap < s.Cfg.Scheduler.MinInterval {
		return fmt.Sprintf("runs would be %s apart; the minimum is %s", gap, s.Cfg.Scheduler.MinInterval)
	}
	if x.SessionID != "" && x.ProjectID != "" {
		return "choose a session or a project, not both"
	}
	if x.SessionID != "" {
		sess, err := s.Store.GetSession(r.Context(), x.SessionID)
		if err != nil || sess.UserID != owner.ID {
			return "unknown session"
		}
		x.Model = ""
	} else {
		proj, ok := s.ownedProjectFor(r.Context(), x.ProjectID, owner.ID)
		if !ok {
			return "unknown project"
		}
		if x.Model == "" && proj != nil {
			x.Model = proj.DefaultModel
		}
		if m, ok := s.Models.Model(x.Model); !ok || !m.AllowedFor(owner.Role) {
			return "choose a model you can use"
		}
	}
	x.NextRunAt = time.Time{}
	if x.Enabled {
		next := c.Next(time.Now(), loc)
		if next.IsZero() {
			return "this schedule never runs"
		}
		x.NextRunAt = next.UTC()
	}
	return ""
}

func (s *Server) listSchedules(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	uid := p.User.ID
	if r.URL.Query().Get("all") == "true" && p.Can(auth.PermSessionReadAll) {
		uid = ""
	}
	xs, err := s.Store.ListSchedules(r.Context(), uid)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, xs)
}

func (s *Server) createSchedule(w http.ResponseWriter, r *http.Request) {
	var in scheduleInput
	if !readJSON(w, r, &in) {
		return
	}
	p := principal(r)
	if n, err := s.Store.CountSchedules(r.Context(), p.User.ID); err != nil {
		s.internal(w, r, err)
		return
	} else if n >= s.Cfg.Scheduler.MaxPerUser {
		writeErr(w, 400, "schedule limit reached")
		return
	}
	x := &store.Schedule{UserID: p.User.ID, Enabled: true}
	if msg := s.applySchedule(r, p.User, x, in); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if !s.checkSchedulePrompt(w, r, p.User.ID, in) {
		return
	}
	if err := s.Store.CreateSchedule(r.Context(), x); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "schedule.create", x.ID, map[string]any{"name": x.Name, "cron": x.Cron, "timezone": x.Timezone, "on_approval": x.OnApproval})
	writeJSON(w, 201, x)
}

func (s *Server) updateSchedule(w http.ResponseWriter, r *http.Request) {
	x, ok := s.loadSchedule(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	var in scheduleInput
	if !readJSON(w, r, &in) {
		return
	}
	owner, err := s.Store.GetUser(r.Context(), x.UserID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if msg := s.applySchedule(r, owner, x, in); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if !s.checkSchedulePrompt(w, r, owner.ID, in) {
		return
	}
	if err := s.Store.UpdateSchedule(r.Context(), x); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "schedule.update", x.ID, map[string]any{"cron": x.Cron, "enabled": x.Enabled, "on_approval": x.OnApproval})
	writeJSON(w, 200, x)
}

func (s *Server) deleteSchedule(w http.ResponseWriter, r *http.Request) {
	x, ok := s.loadSchedule(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	if err := s.Store.DeleteSchedule(r.Context(), x.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "schedule.delete", x.ID, map[string]any{"name": x.Name})
	w.WriteHeader(204)
}

// runScheduleNow starts a schedule's task immediately.
func (s *Server) runScheduleNow(w http.ResponseWriter, r *http.Request) {
	x, ok := s.loadSchedule(w, r, "")
	if !ok {
		return
	}
	sid, err := s.launchScheduled(r.Context(), x)
	if err != nil {
		_ = s.Store.RecordScheduleRun(r.Context(), x.ID, "failed", sid, err.Error())
		writeErr(w, 409, err.Error())
		return
	}
	_ = s.Store.RecordScheduleRun(r.Context(), x.ID, "started", sid, "")
	s.audit(r, "schedule.run_now", x.ID, map[string]any{"session": sid})
	writeJSON(w, 202, map[string]string{"session_id": sid})
}

// launchScheduled starts one run of x as its owner. The owner's account,
// role and model access are re-checked every time, so disabling a user or
// demoting them to viewer stops their schedules.
func (s *Server) launchScheduled(ctx context.Context, x *store.Schedule) (string, error) {
	owner, err := s.Store.GetUser(ctx, x.UserID)
	if err != nil {
		return "", err
	}
	if owner.Disabled || !auth.Can(owner.Role, auth.PermSessionRunOwn) || !auth.Can(owner.Role, auth.PermSessionCreate) {
		_ = s.Store.DisableSchedule(ctx, x.ID, "owner can no longer run sessions")
		return "", errors.New("owner can no longer run sessions; schedule disabled")
	}
	var sess *store.Session
	if x.SessionID != "" {
		sess, err = s.Store.GetSession(ctx, x.SessionID)
		if err != nil || sess.UserID != owner.ID {
			_ = s.Store.DisableSchedule(ctx, x.ID, "target session no longer exists")
			return "", errors.New("target session no longer exists; schedule disabled")
		}
	} else {
		title := fmt.Sprintf("%s · %s", x.Name, time.Now().UTC().Format("2006-01-02 15:04 UTC"))
		var status int
		var msg string
		sess, status, msg = s.newSession(ctx, owner, title, x.Model, x.ProjectID, store.SessionConfig{}, nil)
		if sess == nil {
			if status == 400 {
				_ = s.Store.DisableSchedule(ctx, x.ID, msg)
			}
			return "", errors.New(msg)
		}
	}
	text := "[Scheduled run: " + x.Name + "]\n" + x.Prompt
	opts := agent.RunOptions{Unattended: true, DenyApprovals: x.OnApproval != "wait"}
	if err := s.launchRun(sess, owner, text, opts); err != nil {
		return sess.ID, err
	}
	_ = s.Store.Audit(context.WithoutCancel(ctx), owner.ID, "schedule.run", x.ID, "scheduler", map[string]any{"session": sess.ID})
	return sess.ID, nil
}

// StartScheduler runs the scheduler until ctx ends (unless disabled).
func (s *Server) StartScheduler(ctx context.Context) {
	if s.Cfg.Scheduler.Disabled {
		slog.Info("scheduler disabled")
		return
	}
	sc := &schedule.Scheduler{Store: s.Store, Launch: s.launchScheduled, Poll: s.Cfg.Scheduler.PollInterval}
	go sc.Run(ctx)
}

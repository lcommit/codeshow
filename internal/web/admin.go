package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/lcommit/codeshow/internal/store"
)

func (w *Web) adminPage(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	ctx := r.Context()
	users, err := w.st.ListAccounts(ctx)
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	reports, err := w.st.ListReports(ctx, false)
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	all, err := w.st.ListSessions(ctx, 0)
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	var down []*store.Session
	live := 0
	for _, ss := range all {
		if ss.TakenDown != "" {
			down = append(down, ss)
		}
		if ss.Ended == nil {
			live++
		}
	}
	tl, err := w.st.ListThrowaway(ctx)
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	tc := w.o.Config.EffectiveThrowaway()
	w.render(rw, r, 200, "admin", page{Title: "Admin", User: a, CSRF: ws.CSRF, Data: map[string]any{
		"Users": users, "Reports": reports, "TakenDown": down, "Sessions": len(all), "Live": live,
		"Limits":    w.limits,
		"Throwaway": map[string]any{"List": tl, "Anonymous": tc.Anonymous, "Idle": tc.IdleTimeout.Duration.String(), "Max": tc.MaxDuration.Duration.String()},
	}})
}

// adminThrowawayEnd deletes a live throwaway session now (its viewers see that it ended).
func (w *Web) adminThrowawayEnd(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	ss, err := w.st.GetSession(r.Context(), r.PathValue("id"))
	if err != nil || !ss.Throwaway {
		w.fail(rw, r, 404, "No such throwaway session.")
		return
	}
	if err := w.o.Server.DeleteThrowaway(r.Context(), ss.ID, "admin"); err != nil && !errors.Is(err, store.ErrNotFound) {
		w.internal(rw, r, err)
		return
	}
	w.o.Logger.Warn("admin: throwaway session ended", "admin", a.ID, "session", ss.ID, "anonymous", ss.Anonymous)
	w.redirect(rw, r, "admin?m=done")
}

func (w *Web) targetUser(rw http.ResponseWriter, r *http.Request) *store.AccountInfo {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		w.fail(rw, r, 404, "No such account.")
		return nil
	}
	u, err := w.st.GetAccount(r.Context(), id)
	if err != nil {
		w.fail(rw, r, 404, "No such account.")
		return nil
	}
	return u
}

func (w *Web) adminSuspend(on bool) func(http.ResponseWriter, *http.Request, *store.AccountInfo, *store.WebSession) {
	return func(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
		u := w.targetUser(rw, r)
		if u == nil {
			return
		}
		if u.ID == a.ID && on {
			w.fail(rw, r, 400, "You cannot suspend your own account.")
			return
		}
		if err := w.st.SetSuspended(r.Context(), u.ID, on); err != nil {
			w.internal(rw, r, err)
			return
		}
		w.o.Logger.Warn("admin: account suspension changed", "admin", a.ID, "account", u.ID, "suspended", on)
		w.redirect(rw, r, "admin?m=done")
	}
}

func (w *Web) adminRole(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	u := w.targetUser(rw, r)
	if u == nil {
		return
	}
	role := r.PostFormValue("role")
	if u.ID == a.ID && role != "admin" {
		w.fail(rw, r, 400, "You cannot remove your own admin role here (use the CLI).")
		return
	}
	if err := w.st.SetRole(r.Context(), u.ID, role); err != nil {
		w.fail(rw, r, 400, err.Error())
		return
	}
	w.o.Logger.Warn("admin: role changed", "admin", a.ID, "account", u.ID, "role", role)
	w.redirect(rw, r, "admin?m=done")
}

func (w *Web) adminQuota(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	u := w.targetUser(rw, r)
	if u == nil {
		return
	}
	q := u.Quota
	if v := strings.TrimSpace(r.PostFormValue("storage_mb")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			w.fail(rw, r, 400, "Storage must be a number of MB (0 = server default, -1 = unlimited).")
			return
		}
		if n > 0 {
			n <<= 20
		}
		q.Storage = n
	}
	if v := strings.TrimSpace(r.PostFormValue("live_sessions")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			w.fail(rw, r, 400, "Live sessions must be a number (0 = server default, -1 = unlimited).")
			return
		}
		q.LiveSessions = n
	}
	if err := w.st.SetQuota(r.Context(), u.ID, q); err != nil {
		w.internal(rw, r, err)
		return
	}
	w.o.Logger.Warn("admin: quota changed", "admin", a.ID, "account", u.ID)
	w.redirect(rw, r, "admin?m=done")
}

func (w *Web) adminTakedown(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	ss, err := w.st.TakeDown(r.Context(), r.PostFormValue("target"), r.PostFormValue("reason"))
	if errors.Is(err, store.ErrNotFound) {
		w.fail(rw, r, 404, "No session or snapshot matches that link, id or hash.")
		return
	}
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	w.o.Server.SessionChanged(r.Context(), ss.ID)
	if id, err := strconv.ParseInt(r.PostFormValue("report"), 10, 64); err == nil {
		_ = w.st.ResolveReport(r.Context(), id)
	}
	w.o.Logger.Warn("admin: takedown", "admin", a.ID, "session", ss.ID, "account", ss.AccountID)
	w.redirect(rw, r, "admin?m=done")
}

func (w *Web) adminRestore(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	ss, err := w.st.Restore(r.Context(), r.PostFormValue("target"))
	if err != nil {
		w.fail(rw, r, 404, "No such session.")
		return
	}
	w.o.Server.SessionChanged(r.Context(), ss.ID)
	w.o.Logger.Warn("admin: takedown lifted", "admin", a.ID, "session", ss.ID)
	w.redirect(rw, r, "admin?m=done")
}

func (w *Web) adminResolve(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || w.st.ResolveReport(r.Context(), id) != nil {
		w.fail(rw, r, 404, "No such open report.")
		return
	}
	w.redirect(rw, r, "admin?m=done")
}

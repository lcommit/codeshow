package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/store"
)

type sessionRow struct {
	*store.Session
	Live   string
	Frozen string
	Files  int
	Size   int64
	State  string
}

type keyRow struct {
	*store.Key
	Status string
}

func (w *Web) keyRows(keys []*store.Key) []keyRow {
	now := w.o.Now()
	out := make([]keyRow, 0, len(keys))
	for _, k := range keys {
		st := "active"
		switch {
		case k.Revoked != nil:
			st = "revoked"
		case k.Expires != nil && !now.Before(*k.Expires):
			st = "expired"
		}
		out = append(out, keyRow{k, st})
	}
	return out
}

func (w *Web) sessionRows(list []*store.Session, finals []store.FinalSnapshot) []sessionRow {
	byHash := map[string]store.FinalSnapshot{}
	for _, f := range finals {
		byHash[f.Hash] = f
	}
	out := make([]sessionRow, 0, len(list))
	base := w.public.String()
	for _, ss := range list {
		row := sessionRow{Session: ss, Live: server.LiveLink(base, ss.ID), State: "live"}
		if ss.Ended != nil {
			row.State = "ended"
		}
		if ss.TakenDown != "" {
			row.State = "taken down"
		}
		if ss.Final != "" {
			row.Frozen = server.FrozenLink(base, ss.Final)
		}
		if f, ok := byHash[ss.Final]; ok {
			row.Files, row.Size = f.Files, f.Size
		}
		out = append(out, row)
	}
	return out
}

func (w *Web) dashboard(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	ctx := r.Context()
	keys, err := w.st.ListKeys(ctx, a.ID)
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	sessions, err := w.st.ListSessions(ctx, a.ID)
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	finals, err := w.st.ListFinal(ctx, a.ID)
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	rows := w.sessionRows(sessions, finals)
	w.render(rw, r, 200, "dashboard", page{Title: "Dashboard", User: a, CSRF: ws.CSRF, Data: map[string]any{
		"Keys":     w.keyRows(keys),
		"Sessions": rows,
		"Limits":   w.accountLimits(a),
	}})
}

type limitsView struct {
	Storage, LiveSessions, Keys int64
}

func (w *Web) accountLimits(a *store.AccountInfo) limitsView {
	l := limitsView{Storage: w.limits.StoragePerAccount, LiveSessions: int64(w.limits.LiveSessions), Keys: int64(w.limits.KeysPerAccount)}
	if a.Quota.Storage != 0 {
		l.Storage = max(a.Quota.Storage, 0)
	}
	if a.Quota.LiveSessions != 0 {
		l.LiveSessions = int64(max(a.Quota.LiveSessions, 0))
	}
	return l
}

var expiryChoices = map[string]time.Duration{"0": 0, "7": 7 * 24 * time.Hour, "30": 30 * 24 * time.Hour, "90": 90 * 24 * time.Hour, "365": 365 * 24 * time.Hour}

func (w *Web) keyCreate(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" {
		name = "key"
	}
	if len(name) > 60 {
		name = name[:60]
	}
	life, ok := expiryChoices[r.PostFormValue("expires")]
	if !ok {
		w.fail(rw, r, 400, "Pick an expiry from the list.")
		return
	}
	var scopes []string
	for _, sc := range r.PostForm["scope"] {
		if !store.ValidScope(sc) {
			w.fail(rw, r, 400, "Unknown scope.")
			return
		}
		scopes = append(scopes, sc)
	}
	if len(scopes) == 0 {
		w.fail(rw, r, 400, "Pick at least one scope.")
		return
	}
	if lim := w.accountLimits(a).Keys; lim > 0 && int64(a.Keys) >= lim {
		w.fail(rw, r, 409, fmt.Sprintf("You already have %d active keys (the limit). Revoke one first.", a.Keys))
		return
	}
	var exp *time.Time
	if life > 0 {
		t := w.o.Now().Add(life)
		exp = &t
	}
	token, k, err := w.st.CreateKey(r.Context(), a.ID, name, scopes, exp)
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	w.o.Logger.Info("key created", "account", a.ID, "key", k.Prefix)
	w.render(rw, r, 200, "key-created", page{Title: "New key", User: a, CSRF: ws.CSRF, Data: map[string]any{"Token": token, "Key": k}})
}

func (w *Web) keyRevoke(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	id := r.PathValue("id")
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		w.fail(rw, r, 404, "No such key.")
		return
	}
	if err := w.st.RevokeKey(r.Context(), a.ID, id); err != nil {
		w.fail(rw, r, 404, "No such active key.")
		return
	}
	w.o.Logger.Info("key revoked", "account", a.ID, "key_id", id)
	w.redirect(rw, r, "dashboard?m=key-revoked")
}

func (w *Web) keyRotate(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		w.fail(rw, r, 404, "No such key.")
		return
	}
	token, k, err := w.st.RotateKey(r.Context(), a.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		w.fail(rw, r, 404, "No such key.")
		return
	}
	if err != nil {
		w.fail(rw, r, 409, err.Error())
		return
	}
	w.o.Logger.Info("key rotated", "account", a.ID, "key", k.Prefix)
	w.render(rw, r, 200, "key-created", page{Title: "Rotated key", User: a, CSRF: ws.CSRF, Data: map[string]any{"Token": token, "Key": k, "Rotated": true}})
}

// ownSession loads one of the account's sessions (404 for anyone else's).
func (w *Web) ownSession(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo) *store.Session {
	ss, err := w.st.GetSession(r.Context(), r.PathValue("id"))
	if err != nil || ss.AccountID != a.ID {
		w.fail(rw, r, 404, "No such session.")
		return nil
	}
	return ss
}

func (w *Web) sessionEnd(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	ss := w.ownSession(rw, r, a)
	if ss == nil {
		return
	}
	upd, err := w.o.Server.EndSession(r.Context(), ss.ID)
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	if upd.Deleted { // a throwaway session is deleted, not frozen
		w.redirect(rw, r, "dashboard?m=session-deleted")
		return
	}
	w.redirect(rw, r, "dashboard?m=session-ended")
}

func (w *Web) sessionDelete(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	ss := w.ownSession(rw, r, a)
	if ss == nil {
		return
	}
	if err := w.st.DeleteSession(r.Context(), a.ID, ss.ID); err != nil {
		w.internal(rw, r, err)
		return
	}
	w.o.Server.SessionChanged(r.Context(), ss.ID)
	w.gcSoon()
	w.o.Logger.Info("session deleted", "account", a.ID, "session", ss.ID)
	w.redirect(rw, r, "dashboard?m=session-deleted")
}

// gcSoon reclaims storage after a deletion (blobs uploaded in the last few minutes are kept,
// in case their manifest is still on its way).
func (w *Web) gcSoon() {
	go func() {
		ctx, cancel := bg()
		defer cancel()
		if st, err := w.st.GC(ctx, 5*time.Minute); err != nil {
			w.o.Logger.Error("gc", "err", err)
		} else if st.Files > 0 {
			w.o.Logger.Info("gc", "files", st.Files, "bytes", st.Bytes)
		}
	}()
}

func (w *Web) accountDeleteForm(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	w.render(rw, r, 200, "delete-account", page{Title: "Delete account", User: a, CSRF: ws.CSRF})
}

func (w *Web) accountDelete(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	if strings.TrimSpace(r.PostFormValue("confirm")) != a.Name {
		w.render(rw, r, 400, "delete-account", page{Title: "Delete account", User: a, CSRF: ws.CSRF, Error: "Type your account name exactly to confirm."})
		return
	}
	sessions, _ := w.st.ListSessions(r.Context(), a.ID)
	if err := w.st.DeleteAccount(r.Context(), a.ID); err != nil {
		w.internal(rw, r, err)
		return
	}
	for _, ss := range sessions {
		w.o.Server.SessionChanged(r.Context(), ss.ID)
	}
	w.gcSoon()
	w.setCookie(rw, w.cookie, "", -1, w.base, true)
	w.o.Logger.Info("account deleted by its owner", "account", a.ID)
	w.redirect(rw, r, "home?m=deleted")
}

package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tgerr"

	"github.com/sartoopjj/thefeed/internal/client"
	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

// HTTP surface for the "Tel" tab. Every call is bounded: an RPC over the
// tunnel is many DNS queries, and a hung request would wedge the UI.

func (s *Server) telHubOrFail(w http.ResponseWriter, r *http.Request) *telHub {
	w.Header().Set("Cache-Control", "no-store")
	h := s.telAccountHub(r.Header.Get(telAccountHeader))
	if h == nil {
		http.Error(w, "telegram bridge not available", http.StatusNotFound)
		return nil
	}
	return h
}

// handleTelInfo reports what the UI needs to choose a screen: is a session
// stored, are we connected, which configs can carry the tunnel.
func (s *Server) handleTelInfo(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	h.mu.Lock()
	// Having a bridge is not the same as having a connection. gotd's Run loop
	// clears the client when it exits, and the bridge object stays behind
	// answering every call with "not connected" -- so reporting "connected"
	// from its mere existence is what let the UI show a live link while
	// nothing, not even sending a message, could get through. The bridge is
	// only published once Start has succeeded, so this cannot flap during a
	// connect.
	connected := h.bridge != nil && h.bridge.Running()
	serverKey := h.serverKey
	lastErr, lastErrKey := h.lastErr, h.lastErrKey
	connecting := h.connecting
	h.mu.Unlock()
	cells := h.cells.Load()

	watch, querySize := h.querySettings()
	apiID, apiHash, isDefault := h.apiCredentials()
	resp := map[string]any{
		// Whether an account is signed in -- confirmed by Telegram, not guessed
		// from a file that exists whenever gotd has minted any key at all.
		"hasSession": h.wasAuthorized(),
		"connected":  connected,
		"server":     serverKey,
		// Without app credentials nothing can connect, so the UI asks for them
		// first rather than letting the bridge fail with a raw error.
		"hasCredentials": apiID > 0 && apiHash != "",
		// Shared backend: the session lives on the machine running the client,
		// so every browser pointed here shares the account.
		"shared": s.sharedBackend,
		// The bundled pair is in use: the UI says it is shared and offers to
		// replace it. Its values are never sent here.
		"defaultCredentials": isDefault,
		// Whether this build carries a default to go back to.
		"defaultAvailable": telDefaultAvailable(),
		// Background checking, so the menu can show its state.
		"watch":     watch,
		"querySize": querySize,
	}
	if identity := h.identity(); identity != nil {
		resp["accountIdentity"] = identity
	}
	// The user's own pair is echoed so a typo is visible and fixable.
	if !isDefault {
		resp["apiId"] = apiID
		resp["apiHash"] = apiHash
	}
	// connecting + cells let the UI show that a slow link is still moving
	// rather than an unmoving spinner.
	resp["connecting"] = connecting
	resp["cells"] = cells
	// Where the message in flight has got, and what is still coming back, so
	// the UI shows a bar rather than a number that only climbs.
	resp["phase"] = h.currentPhase()
	// Set when a dropped connection can be rebuilt without asking the user
	// which server to use again.
	resp["resumeServer"] = h.resumeServer()
	resp["sentCells"] = h.sentCells.Load()
	resp["totalCells"] = h.totalCells.Load()
	resp["downLeft"] = h.downLeft.Load()
	resp["fileTransfer"] = h.fileTransfers.Load() > 0
	if h.accountID != "" {
		if account, ok := s.findTelAccount(h.accountID); ok {
			resp["photoQuality"] = account.PhotoQuality
		}
	}
	if lastErr != "" {
		resp["error"] = lastErr
		resp["reason"] = lastErrKey
	}
	// Configs whose server advertises the tunnel, from the signed metadata
	// bit — no probing, so opening the tab costs nothing.
	var servers []map[string]any
	if pl, err := s.loadProfiles(); err == nil {
		if h.accountID == "" {
			resp["photoQuality"] = pl.TelPhotoQuality
		}
		for _, p := range pl.Profiles {
			if strings.TrimSpace(p.Config.ServerKey) == "" {
				continue
			}
			key := chatServerKey(p.Config.Domain)
			advertised, fresh := s.mtpAdvVerified(key)
			servers = append(servers, map[string]any{
				"key":    key,
				"name":   p.Nickname,
				"domain": p.Config.Domain,
				// A server that once said yes stays offered even when the bit
				// is stale; "verified" carries whether we have checked lately,
				// so the UI can mark it unconfirmed instead of hiding it.
				"tunnel":   advertised,
				"verified": fresh,
			})
		}
	}
	resp["servers"] = servers
	writeJSON(w, resp)
}

// handleTelConnect brings up the tunnel on one config.
func (s *Server) handleTelConnect(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Server string `json:"server"`
		Lang   string `json:"lang"`
	}
	_ = s.telDecode(r, &req)
	if req.Lang == "fa" || req.Lang == "en" {
		h.mu.Lock()
		h.lang = req.Lang
		h.mu.Unlock()
	}

	cfg, nickname, ok := s.configForServerKey(chatServerKey(req.Server))
	if !ok {
		http.Error(w, "unknown config", http.StatusBadRequest)
		return
	}
	// A new attempt makes the previous failure stale; this path does not go
	// through beginOp, so it clears it itself.
	h.setErr(nil)

	want := chatServerKey(cfg.Domain)
	h.mu.Lock()
	if h.bridge != nil && h.serverKey == want {
		h.mu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "already": true})
		return
	}
	if h.connecting && h.connectingKey == want {
		h.mu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "connecting": true})
		return
	}
	// Another config is up or on its way: picking this one is a switch.
	stop := func() {}
	if h.bridge != nil || h.connecting {
		stop = h.detachLocked()
	}
	h.connecting, h.connectingKey = true, want
	gen := h.connGen
	// The only place the running total restarts: it counts what THIS
	// connection has cost, which is what the UI reports "in total".
	h.cells.Store(0)
	h.lastErr, h.lastErrKey = "", ""
	base := h.ctx
	h.mu.Unlock()
	stop()

	// Runs in the background and answers now: the handshake outlives any
	// browser timeout. The UI follows /api/tel/info.
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, telConnectTimeout)
	h.mu.Lock()
	if h.connGen == gen {
		h.connectCancel = cancel
	}
	h.mu.Unlock()
	go func() {
		defer cancel()
		err := h.connect(ctx, cfg, nickname, gen)
		if h.connectDone(gen, err) {
			h.setErr(err)
		}
	}()
	writeJSON(w, map[string]any{"ok": true, "connecting": true})
}

// handleTelCredentials stores the user's own app credentials, which identify
// an app to Telegram rather than a user.
func (s *Server) handleTelCredentials(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		APIID   int    `json:"apiId"`
		APIHash string `json:"apiHash"`
		// UseDefault drops the user's own pair and goes back to the bundled one.
		UseDefault bool `json:"useDefault"`
	}
	if err := s.telDecode(r, &req); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	oldID, oldHash, wasDefault := h.apiCredentials()
	if req.UseDefault {
		if !telDefaultAvailable() {
			http.Error(w, "this build has no default credentials", 400)
			return
		}
		req.APIID, req.APIHash = 0, ""
	} else if req.APIID <= 0 || strings.TrimSpace(req.APIHash) == "" {
		http.Error(w, "api id and hash required", 400)
		return
	}
	// Whether the app identity the session was made under changes.
	changed := !wasDefault
	if !req.UseDefault {
		changed = wasDefault || oldID != req.APIID || oldHash != strings.TrimSpace(req.APIHash)
	}
	if err := h.setAPICredentials(req.APIID, req.APIHash); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// A stored session belongs to the app that created it: Telegram ties the
	// authorization to the api id it was signed in with. Keeping it across a
	// credential change connects under one app identity with a key issued to
	// another, and does so silently until something refuses it.
	//
	// So the session goes with the credentials and the user signs in again --
	// better said out loud than as a login that fails days later. An unchanged
	// save, the common case, signs nobody out.
	if changed {
		h.disconnect()
		if err := h.wipeSession(); err != nil {
			s.addLog("[tel] credentials changed but the session would not go: " + err.Error())
		}
	}
	writeJSON(w, map[string]any{"ok": true, "signedOut": changed})
}

// cachedDialogPage wraps cached rows as a page, INCLUDING whether another one
// exists and where it continues from. Built from the rows alone it would claim
// "no more pages", and since the cache serves every unforced first page that
// hides "load more chats" entirely.
//
// The rule is the live path's own: a short page ends the list. The cursor comes
// from the last cached row, which carries what Telegram needs to continue.
func cachedDialogPage(cached []tgbridge.Dialog, limit, total int, complete bool) *tgbridge.DialogPage {
	page := &tgbridge.DialogPage{Dialogs: cached, TotalKnown: total}
	// Telegram saying "that was the last page" is the only trustworthy end
	// marker. The count is not one: it includes rows this client cannot map,
	// so "held < total" can stay true however many pages are fetched -- a list
	// stuck on "197 of 198" with a button that fetches nothing.
	//
	// It is still worth showing: forty rows of three hundred and forty of
	// forty look identical without it.
	if complete {
		return page
	}
	if total > 0 {
		if len(cached) >= total {
			return page
		}
	} else if limit <= 0 || len(cached) < limit {
		return page
	}
	last := cached[len(cached)-1]
	// Without a top message there is nothing to page from; claiming another
	// page exists would hand the user a button that fetches the same rows.
	if last.TopMsg == 0 {
		return page
	}
	page.More = true
	page.NextID = last.TopMsg
	page.NextDate = last.When
	page.NextPeer = last.Peer
	return page
}

// handleTelRecheck re-reads each config's metadata, since the tunnel bit
// otherwise only arrives with ordinary feed traffic.
func (s *Server) handleTelRecheck(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	pl, err := s.loadProfiles()
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_generic"})
		return
	}
	// One fetch per config, in parallel, waiting only for a first paint: a
	// dead config must not hold the answer for its whole timeout.
	h.mu.Lock()
	bg := h.ctx
	h.mu.Unlock()
	if bg == nil {
		bg = context.Background()
	}
	resolvers := s.chatResolvers()
	var wg sync.WaitGroup
	for _, p := range pl.Profiles {
		if strings.TrimSpace(p.Config.ServerKey) == "" {
			continue
		}
		wg.Add(1)
		go func(cfg Config) {
			defer wg.Done()
			// Detached from the request: it outlives the answer below.
			fctx, cancel := context.WithTimeout(bg, telRecheckTimeout)
			defer cancel()
			f, err := s.buildChatFetcher(cfg, resolvers, fctx)
			if err != nil {
				return
			}
			// The metadata callback records the verified bit; the result here
			// is irrelevant, so a failure leaves the old answer alone.
			_, _ = f.FetchMetadata(fctx)
		}(p.Config)
	}
	waitUpTo(&wg, telRecheckFirstPaint)

	// Answer with whatever has landed, so the UI updates immediately.
	s.handleTelInfo(w, r)
}

func (s *Server) handleTelDisconnect(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	// POST, like every other endpoint that changes something. The cross-site
	// guard deliberately lets GET through -- a read cannot be an attack -- so
	// without this any page the user happened to open could tear down their
	// tunnel with an <img src> pointed at the loopback port.
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	h.disconnect()
	// Chosen deliberately, so stop offering to resume it.
	h.forgetResume()
	writeJSON(w, map[string]any{"ok": true})
}

// telAuther is the part of the bridge the login steps use.
type telAuther interface {
	SendCode(ctx context.Context, phone string) (tgbridge.CodeSent, error)
	ResendCode(ctx context.Context, phone, codeHash string) (tgbridge.CodeSent, error)
	SignIn(ctx context.Context, phone, code, codeHash string, byEmail bool) error
	SetupLoginEmail(ctx context.Context, phone, codeHash, email string) (string, error)
	VerifyLoginEmail(ctx context.Context, phone, codeHash, code string) (tgbridge.CodeSent, error)
	PasswordHint(ctx context.Context) string
}

// telAuthLinked reports whether there is a connection to log in over.
var telAuthLinked = func(h *telHub) bool {
	_, err := h.current()
	return err == nil
}

// telAuthCall runs one login step. once: never repeat it on a rebuilt
// connection (see withBridgeOnce).
var telAuthCall = func(ctx context.Context, h *telHub, once bool, fn func(telAuther) error) error {
	call := func(b *tgbridge.Bridge) error { return fn(b) }
	if once {
		return h.withBridgeOnce(ctx, call)
	}
	return h.withBridge(ctx, call)
}

// codeSentJSON is the answer to every step that leaves a code on its way.
func codeSentJSON(c tgbridge.CodeSent) map[string]any {
	if c.Done {
		return map[string]any{"ok": true, "done": true}
	}
	return map[string]any{"ok": true, "codeHash": c.Hash, "via": c.Via, "emailPattern": c.EmailPattern}
}

// logCodeVia records where Telegram put the code, so "no code came" can be
// told apart from "it went somewhere else". No number, no address.
func (h *telHub) logCodeVia(step string, c tgbridge.CodeSent) {
	via := c.Via
	if c.Done {
		via = "none needed"
	} else if via == "" {
		via = "unknown"
	}
	h.s.addLog("[tel] " + step + ": code via " + via)
}

// handleTelAuth drives the login steps. The code is sent by Telegram to the
// user's own device and typed here; it never passes through the relay.
func (s *Server) handleTelAuth(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		// status | code | resend | signin | password | emailsetup | emailverify | logout
		Action   string `json:"action"`
		Phone    string `json:"phone"`
		Code     string `json:"code"`
		CodeHash string `json:"codeHash"`
		Password string `json:"password"`
		Email    string `json:"email"`
		// Via is where the code being signed in with came from; "email"
		// changes the field Telegram expects it in.
		Via string `json:"via"`
	}
	if err := s.telDecode(r, &req); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	// Signing out is handled BEFORE the connection check, and outside the
	// operation lock.
	//
	// Every other action here asks Telegram something and is meaningless
	// without a link. Signing out is the opposite: the account lives in a file
	// on this machine, and removing it is local. Refusing it when nothing is
	// connected meant that during a shutdown -- exactly when someone most
	// needs their account off their device -- the app answered "not
	// connected" and kept the session.
	if req.Action == "logout" {
		s.telLogout(w, r, h)
		return
	}
	if !telAuthLinked(h) {
		writeJSON(w, map[string]any{"ok": false, "error": "not connected", "reason": "tel_err_not_connected"})
		return
	}
	h.beginOp()
	defer h.endOp()
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()

	switch req.Action {
	case "status":
		gen := h.wipes.Load()
		var st *auth.Status
		err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
			var e error
			st, e = b.AuthStatus(ctx)
			return e
		})
		if err != nil {
			// Telegram says this key belongs to nobody. That happens when a
			// connect without a session made gotd mint a fresh key: the file
			// exists but is useless, and keeping it would send the user round
			// this loop again on the next start.
			if isUnregisteredKey(err) {
				h.rememberAuthorized(false)
				_ = h.wipeSession()
			}
			telFail(w, h, err)
			return
		}
		// A confirmed answer, remembered: a later connection drop must not be
		// mistaken for a logout.
		h.rememberAuthorized(st.Authorized)
		resp := map[string]any{"ok": true, "authorized": st.Authorized}
		if st.Authorized && st.User != nil {
			h.rememberIdentity(telIdentity{
				Name:     strings.TrimSpace(st.User.FirstName + " " + st.User.LastName),
				Username: st.User.Username,
			}, gen)
			resp["user"] = map[string]any{
				"id": st.User.ID, "firstName": st.User.FirstName,
				"lastName": st.User.LastName, "username": st.User.Username,
			}
		}
		writeJSON(w, resp)

	case "code":
		var sent tgbridge.CodeSent
		err := telAuthCall(ctx, h, true, func(b telAuther) error {
			var e error
			sent, e = b.SendCode(ctx, strings.TrimSpace(req.Phone))
			return e
		})
		if err != nil {
			telFailAs(w, h, err, "tel_err_lost_code_hash")
			return
		}
		h.logCodeVia("code", sent)
		writeJSON(w, codeSentJSON(sent))

	case "resend":
		phone := strings.TrimSpace(req.Phone)
		var sent tgbridge.CodeSent
		err := telAuthCall(ctx, h, true, func(b telAuther) error {
			var e error
			sent, e = b.ResendCode(ctx, phone, req.CodeHash)
			// resendCode needs a next delivery method; without one Telegram
			// says SEND_CODE_UNAVAILABLE, so ask for a fresh code instead.
			if e != nil && tgerr.Is(e, "SEND_CODE_UNAVAILABLE") {
				sent, e = b.SendCode(ctx, phone)
			}
			return e
		})
		if err != nil {
			telFailAs(w, h, err, "tel_err_lost_code_hash")
			return
		}
		h.logCodeVia("resend", sent)
		writeJSON(w, codeSentJSON(sent))

	case "emailsetup":
		// Telegram sent no code: it wants a login email first. This sends a
		// code to that email, to prove the user can read it.
		var pattern string
		err := telAuthCall(ctx, h, true, func(b telAuther) error {
			var e error
			pattern, e = b.SetupLoginEmail(ctx, strings.TrimSpace(req.Phone), req.CodeHash, strings.TrimSpace(req.Email))
			return e
		})
		if err != nil {
			telFailAs(w, h, err, "tel_err_lost_code_hash")
			return
		}
		writeJSON(w, map[string]any{"ok": true, "emailPattern": pattern})

	case "emailverify":
		// The email is proven; Telegram now sends the login code itself.
		var sent tgbridge.CodeSent
		err := telAuthCall(ctx, h, true, func(b telAuther) error {
			var e error
			sent, e = b.VerifyLoginEmail(ctx, strings.TrimSpace(req.Phone), req.CodeHash, strings.TrimSpace(req.Code))
			return e
		})
		if err != nil {
			telFailAs(w, h, err, "tel_err_lost_code_hash")
			return
		}
		h.logCodeVia("email verified", sent)
		writeJSON(w, codeSentJSON(sent))

	case "signin":
		if err := telAuthCall(ctx, h, true, func(b telAuther) error {
			return b.SignIn(ctx, strings.TrimSpace(req.Phone), strings.TrimSpace(req.Code), req.CodeHash, req.Via == "email")
		}); err != nil {
			// A 2FA account needs the password step next; say so explicitly
			// rather than looking like a wrong code.
			if isPasswordNeeded(err) {
				// The hint comes from the same connection, so fetch it while
				// we are still on it.
				var hint string
				_ = telAuthCall(ctx, h, false, func(b telAuther) error {
					hint = b.PasswordHint(ctx)
					return nil
				})
				writeJSON(w, map[string]any{"ok": false, "needPassword": true, "hint": hint})
				return
			}
			telFail(w, h, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true})

	case "password":
		if err := h.withBridgeOnce(ctx, func(b *tgbridge.Bridge) error {
			return b.SignInPassword(ctx, req.Password)
		}); err != nil {
			// SRP parameters belong to the connection, so a rebuilt link needs
			// the step repeating.
			telFail(w, h, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true})

	default:
		http.Error(w, "unknown action", 400)
	}
}

// telLogout removes the account from THIS DEVICE, then tells Telegram if it
// can. Never gated on a connection: see handleTelAuth.
func (s *Server) telLogout(w http.ResponseWriter, r *http.Request, h *telHub) {
	// The account comes off this device first, before anything that can hang
	// or fail. Deleting the key and the conversations is the part that matters
	// and the part that cannot go wrong: it is a file on this machine.
	h.endSessions()
	wipeErr := h.wipeSession()

	// Revoking the key at Telegram is worth doing and not worth waiting for:
	// withBridge REBUILDS a dead connection first, so on a down link this
	// would sit through a fifteen-minute reconnect to deliver a message that
	// only matters if it arrives.
	//
	// gotd keeps the auth key in memory, so the bridge can still carry the
	// revocation after the file is gone.
	var logoutErr error
	if _, err := h.current(); err != nil {
		// Nothing to send it over. Not a failure of the sign-out: the account
		// is already off this device.
		logoutErr = err
	} else {
		lctx, lcancel := context.WithTimeout(r.Context(), telLogoutRemoteTimeout)
		logoutErr = h.withBridgeOnce(lctx, func(b *tgbridge.Bridge) error {
			return b.LogOut(lctx)
		})
		lcancel()
	}
	h.disconnect()
	// A call that was still running may have filled the cache meanwhile.
	h.store().Forget()

	// ok reports what the user asked for: is the account off this device?
	// Whether Telegram heard about it is separate, and reported separately.
	resp := map[string]any{"ok": wipeErr == nil}
	if logoutErr != nil {
		resp["remoteError"] = logoutErr.Error()
	}
	if wipeErr != nil {
		resp["error"] = wipeErr.Error()
	}
	writeJSON(w, resp)
}

// handleTelDialogs lists conversations.
func (s *Server) handleTelDialogs(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	connected := true
	if _, err := h.current(); err != nil {
		connected = false
	}
	// A manual refresh also reads the update stream: the list carries no
	// blocks, mutes or reads made on another device, the stream does.
	// Deferred before endOp so it runs after it (it stands aside for ops).
	if connected && r.URL.Query().Get("refresh") == "1" {
		defer h.refreshDialogs()
	}
	h.beginOp()
	defer h.endOp()
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()

	q := r.URL.Query()
	filter := telDialogFilter(q)
	// A warm cache answers at once, and the refresh runs behind the answer.
	// Fetching the list costs about a minute on a degraded link, and almost
	// all of that is spent re-reading conversations that have not changed.
	//
	// refresh=1 is the user asking Telegram, not us. Without it the cache
	// answered every first page for ever, so a conversation started elsewhere
	// -- a channel joined on the phone, a chat opened from another client --
	// never appeared no matter how many times the list was reloaded.
	firstPage := filter.OffsetID == 0 && filter.OffsetDate == 0
	forced := q.Get("refresh") == "1"
	// cacheOnly never touches the bridge, so it can be served while a connect
	// or another operation holds the tunnel. That is what lets a freshly
	// loaded page show the conversations it already has instead of an empty
	// section, without competing for the one link.
	if q.Get("cacheOnly") == "1" {
		cached := h.store().Dialogs()
		if len(cached) == 0 {
			writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_no_cache"})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "cached": true,
			"page": cachedDialogPage(cached, filter.Limit, h.store().DialogTotal(), h.store().DialogsComplete())})
		return
	}
	if firstPage && !forced {
		if cached := h.store().Dialogs(); len(cached) > 0 {
			// Only refresh when there is a link to refresh over; the answer
			// itself does not depend on one. Conversations do not disappear
			// because the tunnel did.
			if connected {
				h.refreshDialogs()
			}
			writeJSON(w, map[string]any{"ok": true, "cached": true,
				"page": cachedDialogPage(cached, filter.Limit, h.store().DialogTotal(), h.store().DialogsComplete())})
			return
		}
	}
	if !connected {
		// A forced refresh with no link still wants the list it has: the
		// conversations did not go anywhere, the tunnel did.
		if cached := h.store().Dialogs(); firstPage && len(cached) > 0 {
			writeJSON(w, map[string]any{"ok": true, "cached": true,
				"page": cachedDialogPage(cached, filter.Limit, h.store().DialogTotal(), h.store().DialogsComplete())})
			return
		}
		// Nothing cached and nowhere to ask.
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_not_connected"})
		return
	}

	var page *tgbridge.DialogPage
	err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		var e error
		page, e = b.Dialogs(ctx, filter)
		return e
	})
	if err != nil {
		// A list we already have beats an error screen: the conversations did
		// not go anywhere, the link did. Served with cached:true so the UI can
		// say the counts may be stale instead of claiming they are current.
		if cached := h.store().Dialogs(); len(cached) > 0 {
			h.setErr(err)
			writeJSON(w, map[string]any{"ok": true, "cached": true,
				"page": cachedDialogPage(cached, filter.Limit, h.store().DialogTotal(), h.store().DialogsComplete())})
			return
		}
		telFail(w, h, err)
		return
	}
	h.setErr(nil)
	// Only a first page replaces the list; a later one would truncate what it
	// was extending.
	if page != nil {
		// Telegram said whether another page follows. A page that does not
		// fill the limit IS the end of the list, and that is the only end
		// marker worth keeping: the dialog COUNT includes rows this client
		// drops, so it can never be reached. A first page that ends the list
		// also completes it -- an account with fewer conversations than one
		// page has no second page to ask for.
		h.store().SetDialogsComplete(!page.More)
	}
	if page != nil && firstPage {
		// Merged for the same reason as the resync: this is the FIRST page of
		// a longer list, not the list. Replacing with it dropped every row
		// past the fortieth each time the list was refreshed -- the pages the
		// user had asked for, gone. Conversations that really are over are
		// removed by the Gone path instead, which Telegram reports outright.
		h.store().MergeDialogs(page.Dialogs)
		h.reconcileCompleteDialogs(page)
		h.store().SettlePins(page.Dialogs)
		// Telegram's count of the whole list, kept so the cached answer can
		// still tell a partial list from a complete one on the next start.
		h.store().SetDialogTotal(page.TotalKnown)
		// The list we just read IS a sync point, so record where the update
		// stream had got to. Without this the cursor stayed at zero, every
		// later poll had to resync from the whole list, and the cheap
		// difference that keeps the list current was never reachable.
		if !h.store().Cursor().Known() {
			var st tgbridge.UpdateState
			if e := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
				var err error
				st, err = b.State(ctx)
				return err
			}); e == nil {
				h.store().SetCursor(st)
			}
		}
	} else if page != nil {
		// A later page, which the user asked for with "load more chats". It
		// cost a page of DNS queries, so it is kept: without this the next
		// start was back to the first forty rows and the press was wasted.
		h.store().MergeDialogs(page.Dialogs)
	}
	writeJSON(w, map[string]any{"ok": true, "page": page})
}

// telHistoryKind tells a history request apart: poll is a check for newer
// messages; looking means the user is at this chat now -- it was just opened
// (no cursor yet) or refreshed by hand (fresh=1). A timer poll is not looking,
// and an older page is neither.
func telHistoryKind(q url.Values) (poll, looking bool) {
	newest := telAtoi(q.Get("offsetId"), 0) == 0
	poll = newest && telAtoi(q.Get("minId"), 0) > 0
	looking = newest && (!poll || q.Get("fresh") == "1")
	return poll, looking
}

// handleTelHistory fetches messages for one conversation.
func (s *Server) handleTelHistory(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	q := r.URL.Query()
	peer, ok := telPeerFromQuery(q, "")
	if !ok {
		http.Error(w, "bad peer", 400)
		return
	}
	// cacheOnly touches no tunnel, so an open conversation can show the
	// messages it already has at once instead of a blank pane for the half
	// minute a page of history costs over DNS. The live fetch follows.
	if q.Get("cacheOnly") == "1" {
		key := telCacheKey(peer)
		// Deleted ids go with it even when nothing is left, so the page drops
		// its own copies of what Telegram deleted.
		cached, deleted := h.store().Thread(key), h.store().Deleted(key)
		if len(cached) > 0 || len(deleted) > 0 {
			writeJSON(w, map[string]any{"ok": true, "cached": true, "messages": cached, "deleted": deleted})
			return
		}
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_no_cache"})
		return
	}
	// Behind this answer, the background refresh: it asks Telegram what
	// changed, which is the only way edits to messages already held arrive
	// (history only returns ids above the cursor), and for a person's chat it
	// re-reads the blocklist, so a block or unblock made on another device
	// shows here. Deferred before endOp so it runs after it -- the refresh
	// stands aside while any op is in flight.
	poll, looking := telHistoryKind(q)
	_, linkErr := h.current()
	if linkErr == nil && (poll || looking) {
		if looking {
			h.noteBlockedInterest(peer)
		}
		defer h.refreshDialogs()
	}
	if linkErr != nil {
		// No link. The messages we already hold are still the messages: answer
		// from the cache rather than with an error, which is what made a
		// restart -- or a page reload before the tunnel was back up -- look
		// like every conversation had been wiped. Newest page only: paging
		// back is a request for messages we are saying we do not have.
		if telAtoi(q.Get("offsetId"), 0) == 0 {
			if cached := h.store().Thread(telCacheKey(peer)); len(cached) > 0 {
				writeJSON(w, map[string]any{"ok": true, "cached": true, "messages": cached})
				return
			}
		}
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_not_connected"})
		return
	}
	h.beginOp()
	defer h.endOp()
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()
	key := telCacheKey(peer)
	var page tgbridge.HistoryPage
	err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		var e error
		page, e = b.HistoryPage(ctx, peer, telAtoi(q.Get("limit"), 30),
			telAtoi(q.Get("offsetId"), 0), telAtoi(q.Get("minId"), 0))
		if e != nil {
			return e
		}
		if !page.Left && (poll || looking) {
			h.syncChannelDeletes(ctx, b, peer, page.ChannelPTS)
		}
		return nil
	})
	if err != nil {
		if peer.ChannelBased() && tgerr.Is(err, "CHANNEL_PRIVATE") && len(h.forgetRemovedDialogs([]tgbridge.Peer{peer})) > 0 {
			writeJSON(w, map[string]any{"ok": true, "gone": true})
			return
		}
		// Same rule as the list: show what we have rather than an empty thread,
		// which is what made a dropped link look like a channel with no posts.
		// Only for the newest page -- paging back is a request for messages we
		// are saying we do not have.
		if telAtoi(q.Get("offsetId"), 0) == 0 {
			if cached := h.store().Thread(telCacheKey(peer)); len(cached) > 0 {
				h.setErr(err)
				writeJSON(w, map[string]any{"ok": true, "cached": true, "messages": cached})
				return
			}
		}
		telFail(w, h, err)
		return
	}
	h.setErr(nil)
	if page.Left && len(h.forgetRemovedDialogs([]tgbridge.Peer{peer})) > 0 {
		writeJSON(w, map[string]any{"ok": true, "gone": true})
		return
	}
	h.store().MergeThread(key, page.Messages)
	writeJSON(w, map[string]any{"ok": true, "messages": page.Messages, "deleted": h.store().Deleted(key)})
}

// handleTelSend sends a text message.
func (s *Server) handleTelSend(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Peer tgbridge.Peer `json:"peer"`
		Text string        `json:"text"`
		// ReplyTo answers an earlier message; 0 is an ordinary send.
		ReplyTo int `json:"replyTo"`
	}
	if err := s.telDecode(r, &req); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		http.Error(w, "empty message", 400)
		return
	}
	if _, err := h.current(); err != nil {
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_not_connected"})
		return
	}
	h.beginOp()
	defer h.endOp()
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()
	var sent tgbridge.Sent
	if err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		var e error
		sent, e = b.SendText(ctx, req.Peer, text, randomID(), req.ReplyTo)
		return e
	}); err != nil {
		h.noteYouBlocked(req.Peer, err)
		telFail(w, h, err)
		return
	}
	h.setErr(nil)
	h.noteDelivered(req.Peer)
	// The id Telegram assigned, so the UI can settle the message it already
	// drew instead of spending a second round trip reading it back -- and its
	// time, Telegram's, since this device's clock may be far off.
	if sent.ID > 0 {
		date := sent.Date
		if date == 0 {
			date = int(time.Now().Unix())
		}
		h.store().MergeThread(telCacheKey(req.Peer), []tgbridge.Message{{
			ID: sent.ID, Text: text, Out: true, Date: date, ReplyTo: req.ReplyTo,
		}})
	}
	writeJSON(w, map[string]any{"ok": true, "msgId": sent.ID, "date": sent.Date})
}

// handleTelDelete removes a conversation: leaving a channel, or clearing a
// private/group history. Destructive, so the UI confirms first.
func (s *Server) handleTelDelete(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Peer tgbridge.Peer `json:"peer"`
		// Revoke also deletes the history for the other side, where Telegram
		// permits it. Off unless the user asked.
		Revoke bool `json:"revoke"`
	}
	if err := s.telDecode(r, &req); err != nil || req.Peer.ID == 0 {
		http.Error(w, "bad request", 400)
		return
	}
	// Direct messages only leave the list: no call, so no link needed.
	if req.Peer.Direct {
		h.store().ForgetPeer([]string{telCacheKey(req.Peer)})
		writeJSON(w, map[string]any{"ok": true})
		return
	}
	if _, err := h.current(); err != nil {
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_not_connected"})
		return
	}
	h.beginOp()
	defer h.endOp()
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()
	if err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		return b.DeleteChat(ctx, req.Peer, req.Revoke)
	}); err != nil {
		telFail(w, h, err)
		return
	}
	h.setErr(nil)
	// Out of the cache too, or a reload brings the conversation back.
	h.store().ForgetPeer([]string{telCacheKey(req.Peer)})
	writeJSON(w, map[string]any{"ok": true})
}

// handleTelResolve finds a peer by @username, so a conversation can be started
// with someone who is not in the dialog list yet.
func (s *Server) handleTelResolve(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Username string `json:"username"`
	}
	if err := s.telDecode(r, &req); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	if strings.TrimSpace(req.Username) == "" {
		http.Error(w, "username required", 400)
		return
	}
	if _, err := h.current(); err != nil {
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_not_connected"})
		return
	}
	h.beginOp()
	defer h.endOp()
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()
	var peer tgbridge.Peer
	if err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		var e error
		peer, e = b.ResolveUsername(ctx, req.Username)
		return e
	}); err != nil {
		telFail(w, h, err)
		return
	}
	h.setErr(nil)
	writeJSON(w, map[string]any{"ok": true, "peer": peer})
}

// handleTelWatch turns background checking on or off.
func (s *Server) handleTelWatch(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		On bool `json:"on"`
	}
	if err := s.telDecode(r, &req); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	if err := h.setWatch(req.On); err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// A fresh opt-in starts from today: messages already sitting unread are
	// not an arrival.
	h.mu.Lock()
	h.unread, h.unreadSeen = 0, false
	h.mu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "watch": req.On})
}

// handleTelPeer re-reads one conversation's row for the read mark behind the
// second tick. One row instead of a page.
func (s *Server) handleTelPeer(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	peer, ok := telPeerFromQuery(r.URL.Query(), "")
	if !ok {
		http.Error(w, "bad peer", 400)
		return
	}
	if _, err := h.current(); err != nil {
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_not_connected"})
		return
	}
	// Marked as an operation like every other call that takes the tunnel.
	// Without it the keepalive ping can fire into this RPC -- the very thing
	// beginOp exists to prevent, and what broke send-code.
	h.beginOp()
	defer h.endOp()
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()
	var d tgbridge.Dialog
	if err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		var e error
		d, e = b.PeerState(ctx, peer)
		return e
	}); err != nil {
		telFail(w, h, err)
		return
	}
	h.setErr(nil)
	writeJSON(w, map[string]any{"ok": true, "dialog": d})
}

// handleTelMembers answers what a conversation's full info says: a
// channel's member count, and the description (a channel's or group's, or a
// person's or bot's bio). GET reads the cache only. POST is the page's own step: opening
// a channel asks Telegram (one call) when its count is not known from the
// list or a read within the day; opening a chat's info (about:true) asks when
// its description was not read within the day -- for a channel the same call
// brings both. A failed read leaves what was there: an old description is
// still shown.
func (s *Server) handleTelMembers(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	var peer tgbridge.Peer
	wantAbout := false
	if r.Method == http.MethodPost {
		var req struct {
			Peer  tgbridge.Peer `json:"peer"`
			About bool          `json:"about"`
		}
		if err := s.telDecode(r, &req); err != nil || req.Peer.ID == 0 {
			http.Error(w, "bad peer", 400)
			return
		}
		peer, wantAbout = req.Peer, req.About
	} else {
		p, ok := telPeerFromQuery(r.URL.Query(), "")
		if !ok {
			http.Error(w, "bad peer", 400)
			return
		}
		peer = p
	}
	key := telCacheKey(peer)
	answer := func() {
		now := time.Now()
		n, known := h.store().Members(key, now)
		about, read, fresh := h.store().About(key, now)
		writeJSON(w, map[string]any{"ok": true, "members": n, "known": known,
			"about": about, "aboutRead": read, "aboutFresh": fresh})
	}
	if r.Method != http.MethodPost {
		answer()
		return
	}
	// The request names the peer by kind, id and hash; the cached row also
	// says whether it is a channel's direct messages, which have neither.
	if cached, ok := h.store().PeerFor(key); ok {
		peer = cached
	}
	channel := peer.ChannelBased() && !peer.Direct
	needed := func() bool {
		if !peer.HasAbout() {
			return false
		}
		now := time.Now()
		_, _, fresh := h.store().About(key, now)
		if wantAbout && !fresh {
			return true
		}
		_, known := h.store().Members(key, now)
		return channel && !known
	}
	if !needed() {
		answer()
		return
	}
	// One read at a time: the chat's step and its info opened together, or
	// two tabs, would otherwise ask Telegram the same thing twice. Whoever
	// waited finds the answer already cached.
	telInfoMu.Lock()
	defer telInfoMu.Unlock()
	if !needed() {
		answer()
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()
	info, err := telReadPeerInfo(ctx, h, peer)
	if errors.Is(err, errTelNoLink) {
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_not_connected"})
		return
	}
	if err != nil && r.Context().Err() != nil {
		// The page gave it up for something the user did: nothing failed.
		return
	}
	if err != nil {
		if !telMembersRefused(err) {
			telFail(w, h, err)
			return
		}
		// Telegram will not say (a private or banned channel, a group we
		// left, a deleted account): held for the day, or every open would
		// ask again.
		h.setErr(nil)
		h.store().SetInfoRefused(key, channel, time.Now())
		answer()
		return
	}
	h.setErr(nil)
	if channel {
		h.store().SetChannelInfo(key, info, time.Now())
	} else {
		h.store().SetAbout(key, info.About, time.Now())
	}
	answer()
}

// telInfoMu serializes full-info reads (see handleTelMembers).
var telInfoMu sync.Mutex

// errTelNoLink is a call that could not be made: no Telegram link.
var errTelNoLink = errors.New("tel: not connected")

// telReadPeerInfo asks Telegram for a conversation's full info: one call. A
// variable so tests can stand in for Telegram.
var telReadPeerInfo = func(ctx context.Context, h *telHub, peer tgbridge.Peer) (tgbridge.PeerInfo, error) {
	if _, err := h.current(); err != nil {
		return tgbridge.PeerInfo{}, errTelNoLink
	}
	h.beginOp()
	defer h.endOp()
	var info tgbridge.PeerInfo
	err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		var e error
		info, e = b.PeerInfo(ctx, peer)
		return e
	})
	return info, err
}

// telMembersRefused tells Telegram declining to describe a channel (private,
// banned, gone: a 400/403/406 answer) from a failure to ask it at all. Only
// the first is an answer worth keeping; a flood wait is about us, not it.
func telMembersRefused(err error) bool {
	return tgerr.IsCode(err, 400, 403, 406)
}

// handleTelRead clears a conversation's unread count. Separate from history so
// reading older messages never marks anything read by accident.
func (s *Server) handleTelRead(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Peer  tgbridge.Peer `json:"peer"`
		MaxID int           `json:"maxId"`
	}
	if err := s.telDecode(r, &req); err != nil || req.Peer.ID == 0 {
		http.Error(w, "bad request", 400)
		return
	}
	if _, err := h.current(); err != nil {
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_not_connected"})
		return
	}
	// Same as every other call that takes the one tunnel: the keepalive must
	// not fire into it.
	h.beginOp()
	defer h.endOp()
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()
	if err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		return b.MarkRead(ctx, req.Peer, req.MaxID)
	}); err != nil {
		telFail(w, h, err)
		return
	}
	h.setErr(nil)
	writeJSON(w, map[string]any{"ok": true})
}

// telFail answers with an i18n key rather than an English sentence; the raw
// text still rides along for the log.
// telFailAs is telFail with a better reason for a LOST REPLY on this specific
// step. Telegram hands back the code's hash in the reply we never received,
// and nothing can fetch it afterwards -- so a code that arrives is unusable
// and the generic "enter the one that arrived" advice cannot be followed.
func telFailAs(w http.ResponseWriter, h *telHub, err error, lostKey string) {
	if !isLostReply(err) {
		telFail(w, h, err)
		return
	}
	h.s.addLog("[tel] failed: " + err.Error())
	h.setErr(err)
	h.dropDeadBridge(err)
	writeJSON(w, map[string]any{"ok": false, "reason": lostKey, "error": err.Error()})
}

func telFail(w http.ResponseWriter, h *telHub, err error) {
	// Always log the real text. The UI shows a translated key, so without this
	// an error we have not mapped is invisible everywhere.
	h.s.addLog("[tel] failed: " + err.Error())
	h.setErr(err)
	// A connection that is gone must not look like one failing call: drop it
	// so the UI offers reconnecting instead of steps that can only fail.
	h.dropDeadBridge(err)
	writeJSON(w, map[string]any{"ok": false, "reason": h.statusKey(err), "error": err.Error()})
}

// telStatusKey maps a bridge error to the UI's i18n key, mirroring how chat
// does it (chatStatusKey). Unknown errors fall back to the generic key.
func telStatusKey(err error) string {
	switch {
	case err == nil:
		return ""
	case isBadAPICredentials(err):
		return "tel_err_bad_credentials"
	// Telegram names the exact login failure; a generic error hides whether
	// the code or the connection is at fault.
	case tgerr.Is(err, "PHONE_CODE_INVALID", "CODE_INVALID", "EMAIL_CODE_INVALID"):
		return "tel_err_code_invalid"
	case tgerr.Is(err, "PHONE_CODE_EXPIRED", "EMAIL_VERIFY_EXPIRED", "EMAIL_HASH_EXPIRED"):
		return "tel_err_code_expired"
	case tgerr.Is(err, "EMAIL_INVALID", "EMAIL_NOT_ALLOWED", "EMAIL_NOT_SETUP"):
		return "tel_err_email_invalid"
	case isSignUpRequired(err):
		return "tel_err_no_account"
	case tgerr.Is(err, "PHONE_CODE_EMPTY"):
		return "tel_err_code_empty"
	case tgerr.Is(err, "PHONE_NUMBER_INVALID"):
		return "tel_err_phone_invalid"
	case tgerr.Is(err, "PHONE_NUMBER_BANNED"):
		return "tel_err_phone_banned"
	case tgerr.Is(err, "PHONE_PASSWORD_FLOOD", "FLOOD_WAIT"):
		return "tel_err_flood"
	// Same story: gotd returns a typed ErrPasswordInvalid rather than the
	// Telegram error name.
	case errors.Is(err, auth.ErrPasswordInvalid), tgerr.Is(err, "PASSWORD_HASH_INVALID"):
		return "tel_err_password_invalid"
	case tgerr.Is(err, "USERNAME_NOT_OCCUPIED", "USERNAME_INVALID"):
		return "tel_err_username"
	case tgerr.Is(err, "PEER_FLOOD"):
		return "tel_err_peer_flood"
	case tgerr.Is(err, "AUTH_RESTART"):
		return "tel_err_auth_restart"
	case tgerr.Is(err, "SEND_CODE_UNAVAILABLE"):
		return "tel_err_send_code_unavailable"
	case tgerr.Is(err, "PREMIUM_ACCOUNT_REQUIRED"):
		return "tel_err_ad_premium"
	case tgerr.Is(err, "AD_EXPIRED"):
		return "tel_err_ad_expired"
	case tgerr.Is(err, "MESSAGE_EDIT_TIME_EXPIRED"):
		return "tel_err_edit_expired"
	case tgerr.Is(err, "MESSAGE_AUTHOR_REQUIRED"):
		return "tel_err_edit_not_yours"
	case tgerr.Is(err, "MESSAGE_DELETE_FORBIDDEN"):
		return "tel_err_delete_forbidden"
	case tgerr.Is(err, "ALLOW_PAYMENT_REQUIRED"):
		return "tel_err_paid"
	case tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED"):
		return "tel_err_forward_protected"
	case tgerr.Is(err, "INVITE_HASH_EXPIRED", "INVITE_HASH_INVALID", "INVITE_HASH_EMPTY"):
		return "tel_err_invite_invalid"
	case tgerr.Is(err, "CHANNELS_TOO_MUCH"):
		return "tel_err_too_many_channels"
	case tgerr.Is(err, "USERS_TOO_MUCH"):
		return "tel_err_chat_full"
	case errors.Is(err, tgbridge.ErrInviteNeedsApp):
		return "tel_err_invite_app"
	case tgerr.Is(err, "YOU_BLOCKED_USER"):
		return "tel_err_you_blocked"
	case tgerr.Is(err, "CHAT_WRITE_FORBIDDEN", "CHAT_SEND_PLAIN_FORBIDDEN", "USER_IS_BLOCKED", "CHAT_ADMIN_REQUIRED"):
		return "tel_err_cannot_write"
	case errors.Is(err, tgbridge.ErrNoDirectMessages):
		return "tel_err_no_direct"
	// Last of the named causes: the call never got its answer back. Telegram
	// may have carried it out anyway, so the user has to be told to look before
	// asking again. Placed after every Telegram error name so a real refusal is
	// always reported as itself.
	case isLostReply(err):
		return "tel_err_lost_reply"
	case tgerr.Is(err, "API_ID_INVALID", "API_ID_PUBLISHED_FLOOD"):
		return "tel_err_bad_credentials"
	case errors.Is(err, client.ErrMTProtoNotOffered):
		return "tel_err_not_offered"
	case errors.Is(err, client.ErrMTProtoServerDisabled):
		return "tel_err_server_disabled"
	case errors.Is(err, client.ErrMTProtoBusy):
		return "tel_err_server_full"
	case errors.Is(err, client.ErrMTProtoNoServerKey):
		return "tel_err_no_key"
	case errors.Is(err, client.ErrMTProtoUnverified):
		return "tel_err_unverified"
	case errors.Is(err, client.ErrMTProtoUnreachable):
		return "tel_err_unreachable"
	case errors.Is(err, tgbridge.ErrNotConnected):
		return "tel_err_not_connected"
	case isDeadConnection(err):
		return "tel_err_disconnected"
	}
	return "tel_err_generic"
}

// telDialogFilter reads a list page request. The cursor is a message
// (offsetId, offsetDate) and the conversation it belongs to (offsetPeer*):
// offsetId is the message, never the peer.
func telDialogFilter(q url.Values) tgbridge.DialogFilter {
	f := tgbridge.DialogFilter{
		Limit:      telAtoi(q.Get("limit"), 40),
		OffsetDate: telAtoi(q.Get("offsetDate"), 0),
		OffsetID:   telAtoi(q.Get("offsetId"), 0),
	}
	if p, ok := telPeerFromQuery(q, "offsetPeer"); ok {
		f.OffsetPeer = p
	}
	return f
}

// telPeerFromQuery rebuilds a peer from query parameters; prefix selects a
// second one ("offsetPeer" → offsetPeerKind, offsetPeerId, offsetPeerAccessHash).
func telPeerFromQuery(q url.Values, prefix string) (tgbridge.Peer, bool) {
	field := func(name string) string {
		if prefix == "" {
			return name
		}
		return prefix + strings.ToUpper(name[:1]) + name[1:]
	}
	id := telAtoi64(q.Get(field("id")))
	if id == 0 {
		return tgbridge.Peer{}, false
	}
	kind := tgbridge.PeerKind(q.Get(field("kind")))
	switch kind {
	case tgbridge.PeerUser, tgbridge.PeerBot, tgbridge.PeerGroup,
		tgbridge.PeerChannel, tgbridge.PeerForum:
	default:
		return tgbridge.Peer{}, false
	}
	return tgbridge.Peer{Kind: kind, ID: id, AccessHash: telAtoi64(q.Get(field("accessHash")))}, true
}

// isBadAPICredentials reports whether Telegram rejected the app's credentials.
func isBadAPICredentials(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToUpper(err.Error())
	return strings.Contains(msg, "API_ID_INVALID") ||
		strings.Contains(msg, "API_ID_PUBLISHED_FLOOD") ||
		strings.Contains(msg, "API_KEY_INVALID")
}

// isPasswordNeeded reports whether sign-in stopped on two-step verification.
// gotd replaces SESSION_PASSWORD_NEEDED with a typed error reading "2FA
// required", so the typed check is the one that fires.
// isSignUpRequired: the number has no Telegram account, whichever way the
// code was entered.
func isSignUpRequired(err error) bool {
	var su *auth.SignUpRequired
	return errors.Is(err, tgbridge.ErrSignUpRequired) || errors.As(err, &su)
}

func isPasswordNeeded(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, auth.ErrPasswordAuthNeeded) {
		return true
	}
	return tgerr.Is(err, "SESSION_PASSWORD_NEEDED") ||
		strings.Contains(strings.ToUpper(err.Error()), "SESSION_PASSWORD_NEEDED")
}

// handleTelMute turns notifications for one conversation on or off.
func (s *Server) handleTelMute(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Peer  tgbridge.Peer `json:"peer"`
		Muted bool          `json:"muted"`
	}
	if err := s.telDecode(r, &req); err != nil || req.Peer.ID == 0 {
		http.Error(w, "bad request", 400)
		return
	}
	h.beginOp()
	defer h.endOp()
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()

	if err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		return b.SetMuted(ctx, req.Peer, req.Muted)
	}); err != nil {
		telFail(w, h, err)
		return
	}
	h.setErr(nil)
	// Reflected locally at once: the setting is Telegram's, but waiting for a
	// round trip to redraw a switch the user just flipped would feel broken on
	// a link this slow.
	h.store().SetMuted(telCacheKey(req.Peer), req.Muted)
	writeJSON(w, map[string]any{"ok": true, "muted": req.Muted})
}

// handleTelStats re-reads view and reaction counts for messages already on
// screen. Counters only: no message bodies cross the link, so a whole screen
// costs a fraction of re-reading the page.
func (s *Server) handleTelStats(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Peer tgbridge.Peer `json:"peer"`
		IDs  []int         `json:"ids"`
		// "views" or "reactions": two Telegram methods, so two requests, so
		// two progress bars that can each name what they are fetching.
		What string `json:"what"`
	}
	if err := s.telDecode(r, &req); err != nil || req.Peer.ID == 0 || len(req.IDs) == 0 {
		http.Error(w, "bad request", 400)
		return
	}
	if _, err := h.current(); err != nil {
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_not_connected"})
		return
	}
	h.beginOp()
	defer h.endOp()
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()
	var stats []tgbridge.MessageStats
	if err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		var e error
		stats, e = b.MessageStatsFor(ctx, req.Peer, req.IDs, req.What)
		return e
	}); err != nil {
		telFail(w, h, err)
		return
	}
	h.setErr(nil)
	h.store().ApplyStats(telCacheKey(req.Peer), stats)
	writeJSON(w, map[string]any{"ok": true, "stats": stats})
}

// handleTelReact sets or clears this account's reaction on one message. An
// empty emoji removes it, which is how tapping your own choice again works.
func (s *Server) handleTelReact(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Peer  tgbridge.Peer `json:"peer"`
		MsgID int           `json:"msgId"`
		Emoji string        `json:"emoji"`
	}
	if err := s.telDecode(r, &req); err != nil || req.Peer.ID == 0 || req.MsgID == 0 {
		http.Error(w, "bad request", 400)
		return
	}
	if _, err := h.current(); err != nil {
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_not_connected"})
		return
	}
	h.beginOp()
	defer h.endOp()
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()
	var rs []tgbridge.Reaction
	if err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		var e error
		rs, e = b.SendReaction(ctx, req.Peer, req.MsgID, req.Emoji)
		return e
	}); err != nil {
		telFail(w, h, err)
		return
	}
	h.setErr(nil)
	// Telegram's own count is the truth, so the cache takes it rather than the
	// optimistic one the UI drew.
	h.store().ApplyStats(telCacheKey(req.Peer),
		[]tgbridge.MessageStats{{ID: req.MsgID, Reactions: rs}})
	writeJSON(w, map[string]any{"ok": true, "reactions": rs, "msgId": req.MsgID})
}

// handleTelJoin subscribes to a channel the user is currently only reading.
func (s *Server) handleTelJoin(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Peer tgbridge.Peer `json:"peer"`
	}
	if err := s.telDecode(r, &req); err != nil || req.Peer.ID == 0 {
		http.Error(w, "bad request", 400)
		return
	}
	if _, err := h.current(); err != nil {
		writeJSON(w, map[string]any{"ok": false, "reason": "tel_err_not_connected"})
		return
	}
	h.beginOp()
	defer h.endOp()
	ctx, cancel := context.WithTimeout(r.Context(), telCallTimeout)
	defer cancel()
	if err := h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		return b.JoinChannel(ctx, req.Peer)
	}); err != nil {
		telFail(w, h, err)
		return
	}
	h.setErr(nil)
	writeJSON(w, map[string]any{"ok": true})
}

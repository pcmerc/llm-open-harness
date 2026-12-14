package server

// SCIM 2.0 provisioning (RFC 7643/7644) at /scim/v2, for identity
// providers such as Entra ID, Okta and OneLogin. The provider holds a
// bearer token from scim.token_env. Users it creates are ordinary
// accounts with scim.default_role (raised by scim.role_mapping from their
// SCIM groups); active=false disables an account and signs it out; DELETE
// schedules deletion with the usual grace period. SCIM groups fill the
// teams linked to them by display name or external id.

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

const (
	scimUserSchema  = "urn:ietf:params:scim:schemas:core:2.0:User"
	scimGroupSchema = "urn:ietf:params:scim:schemas:core:2.0:Group"
	scimListSchema  = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	scimErrSchema   = "urn:ietf:params:scim:api:messages:2.0:Error"
	scimMaxResults  = 200
	// scimGroupBodyBytes fits a group of store.MaxSCIMGroupMembers
	// members (about 80 bytes each) in one PUT.
	scimGroupBodyBytes = 8 << 20
)

func (s *Server) scimRoutes() []route {
	r := func(m, p string, h http.HandlerFunc) route {
		return route{method: m, pattern: "/scim/v2" + p, public: true, h: s.scimAuth(h)}
	}
	return []route{
		r("GET", "/ServiceProviderConfig", s.scimConfig),
		r("GET", "/ResourceTypes", s.scimResourceTypes),
		r("GET", "/Schemas", s.scimSchemas),
		r("GET", "/Users", s.scimListUsers),
		r("POST", "/Users", s.scimCreateUser),
		r("GET", "/Users/{id}", s.scimGetUser),
		r("PUT", "/Users/{id}", s.scimPutUser),
		r("PATCH", "/Users/{id}", s.scimPatchUser),
		r("DELETE", "/Users/{id}", s.scimDeleteUser),
		r("GET", "/Groups", s.scimListGroups),
		r("POST", "/Groups", s.scimCreateGroup),
		r("GET", "/Groups/{id}", s.scimGetGroup),
		r("PUT", "/Groups/{id}", s.scimPutGroup),
		r("PATCH", "/Groups/{id}", s.scimPatchGroup),
		r("DELETE", "/Groups/{id}", s.scimDeleteGroup),
	}
}

// scimAuth answers 404 while SCIM is off and checks the bearer token in
// constant time. Failed attempts are rate limited per IP.
func (s *Server) scimAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.Cfg.SCIM.Enabled {
			scimErr(w, 404, "", "SCIM is turned off")
			return
		}
		want := config.Secret(s.Cfg.SCIM.TokenEnv)
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || len(want) < 32 || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(got)), []byte(want)) != 1 {
			if !s.limit(w, r, "scim-fail:"+s.clientIP(r), "60") {
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="scim"`)
			scimErr(w, 401, "", "a valid SCIM bearer token is required")
			return
		}
		h(w, r)
	}
}

func scimJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func scimErr(w http.ResponseWriter, code int, scimType, detail string) {
	body := map[string]any{"schemas": []string{scimErrSchema}, "status": strconv.Itoa(code), "detail": detail}
	if scimType != "" {
		body["scimType"] = scimType
	}
	scimJSON(w, code, body)
}

// scimRead decodes a SCIM body. Unknown attributes are allowed: providers
// send many this server doesn't keep.
func scimRead(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			scimErr(w, 413, "", "request body too large")
		} else {
			scimErr(w, 400, "invalidSyntax", "invalid JSON body")
		}
		return false
	}
	return true
}

func (s *Server) scimLocation(kind, id string) string {
	return strings.TrimRight(s.Cfg.Server.PublicURL, "/") + "/scim/v2/" + kind + "/" + id
}

// ---------- discovery ----------

func (s *Server) scimConfig(w http.ResponseWriter, r *http.Request) {
	scimJSON(w, 200, map[string]any{
		"schemas":        []string{"urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"},
		"patch":          map[string]bool{"supported": true},
		"bulk":           map[string]any{"supported": false, "maxOperations": 0, "maxPayloadSize": 0},
		"filter":         map[string]any{"supported": true, "maxResults": scimMaxResults},
		"changePassword": map[string]bool{"supported": false},
		"sort":           map[string]bool{"supported": false},
		"etag":           map[string]bool{"supported": false},
		"authenticationSchemes": []map[string]any{{
			"type": "oauthbearertoken", "name": "Bearer token", "description": "The token from scim.token_env", "primary": true}},
	})
}

func (s *Server) scimResourceTypes(w http.ResponseWriter, r *http.Request) {
	rt := func(name, schema string) map[string]any {
		return map[string]any{"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:ResourceType"},
			"id": name, "name": name, "endpoint": "/" + name + "s", "schema": schema}
	}
	scimJSON(w, 200, map[string]any{"schemas": []string{scimListSchema}, "totalResults": 2, "itemsPerPage": 2, "startIndex": 1,
		"Resources": []any{rt("User", scimUserSchema), rt("Group", scimGroupSchema)}})
}

func (s *Server) scimSchemas(w http.ResponseWriter, r *http.Request) {
	attr := func(name, typ string, required bool) map[string]any {
		return map[string]any{"name": name, "type": typ, "multiValued": false, "required": required, "mutability": "readWrite", "returned": "default"}
	}
	user := map[string]any{"id": scimUserSchema, "name": "User", "attributes": []any{
		attr("userName", "string", true), attr("displayName", "string", false), attr("active", "boolean", false), attr("externalId", "string", false),
		map[string]any{"name": "emails", "type": "complex", "multiValued": true, "required": false},
		map[string]any{"name": "name", "type": "complex", "multiValued": false, "required": false}}}
	group := map[string]any{"id": scimGroupSchema, "name": "Group", "attributes": []any{
		attr("displayName", "string", true), attr("externalId", "string", false),
		map[string]any{"name": "members", "type": "complex", "multiValued": true, "required": false}}}
	scimJSON(w, 200, map[string]any{"schemas": []string{scimListSchema}, "totalResults": 2, "itemsPerPage": 2, "startIndex": 1,
		"Resources": []any{user, group}})
}

// ---------- filters and paging ----------

var scimFilterRe = regexp.MustCompile(`(?i)^\s*([a-z][a-z0-9.]*)\s+eq\s+("(?:[^"\\]|\\.)*")\s*$`)

// scimFilter parses the one filter form providers use to find a resource:
// attribute eq "value". ok is false for anything else.
func scimFilter(f string) (attr, value string, ok bool) {
	if strings.TrimSpace(f) == "" {
		return "", "", true
	}
	m := scimFilterRe.FindStringSubmatch(f)
	if m == nil {
		return "", "", false
	}
	v, err := strconv.Unquote(m[2])
	if err != nil {
		return "", "", false
	}
	return strings.ToLower(m[1]), v, true
}

// scimPage reads startIndex (1-based) and count.
func scimPage(r *http.Request) (offset, count int) {
	q := r.URL.Query()
	start, err := strconv.Atoi(q.Get("startIndex"))
	if err != nil || start < 1 {
		start = 1
	}
	count, err = strconv.Atoi(q.Get("count"))
	if err != nil || count < 0 || count > scimMaxResults {
		count = scimMaxResults
		if err != nil {
			count = 100
		}
	}
	return start - 1, count
}

func scimList(w http.ResponseWriter, total, offset int, items []any) {
	scimJSON(w, 200, map[string]any{"schemas": []string{scimListSchema}, "totalResults": total,
		"itemsPerPage": len(items), "startIndex": offset + 1, "Resources": items})
}

// ---------- users ----------

func (s *Server) scimUser(u *store.User) map[string]any {
	out := map[string]any{
		"schemas": []string{scimUserSchema}, "id": u.ID, "userName": u.Email, "displayName": u.Name,
		"name":   map[string]string{"formatted": u.Name},
		"emails": []map[string]any{{"value": u.Email, "type": "work", "primary": true}},
		"active": !u.Disabled,
		"meta": map[string]any{"resourceType": "User", "created": u.CreatedAt.Format(time.RFC3339),
			"lastModified": u.CreatedAt.Format(time.RFC3339), "location": s.scimLocation("Users", u.ID)},
	}
	if u.ExternalID != "" {
		out["externalId"] = u.ExternalID
	}
	return out
}

func (s *Server) scimListUsers(w http.ResponseWriter, r *http.Request) {
	attr, value, ok := scimFilter(r.URL.Query().Get("filter"))
	f := store.UserFilter{Live: true}
	switch attr {
	case "":
	case "username", "emails.value", "emails":
		f.Email = value
	case "externalid":
		f.ExternalID = value
	case "id":
		f.ID = value
	default:
		ok = false
	}
	if !ok {
		scimErr(w, 400, "invalidFilter", `only attribute eq "value" filters on userName, emails.value, externalId or id are supported`)
		return
	}
	if (f.Email != "" || f.ExternalID != "" || f.ID != "") && value == "" {
		scimList(w, 0, 0, []any{})
		return
	}
	offset, count := scimPage(r)
	us, total, err := s.Store.FindUsers(r.Context(), f, offset, count)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	items := make([]any, 0, len(us))
	for _, u := range us {
		items = append(items, s.scimUser(u))
	}
	scimList(w, total, offset, items)
}

// scimLoadUser loads a user SCIM may see: accounts waiting to be deleted
// are gone as far as the provider is concerned.
func (s *Server) scimLoadUser(w http.ResponseWriter, r *http.Request) (*store.User, bool) {
	u, err := s.Store.GetUser(r.Context(), r.PathValue("id"))
	if err == nil && u.DeleteAfter != nil {
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		scimErr(w, 404, "", "user not found")
		return nil, false
	}
	if err != nil {
		s.internal(w, r, err)
		return nil, false
	}
	return u, true
}

func (s *Server) scimGetUser(w http.ResponseWriter, r *http.Request) {
	if u, ok := s.scimLoadUser(w, r); ok {
		scimJSON(w, 200, s.scimUser(u))
	}
}

// userChange is what a SCIM request asks to change on a user.
type userChange struct {
	email, externalID, name *string
	active                  *bool
}

// scimUserIn is a User resource as providers send it.
type scimUserIn struct {
	UserName    string          `json:"userName"`
	ExternalID  *string         `json:"externalId"`
	DisplayName string          `json:"displayName"`
	Name        json.RawMessage `json:"name"`
	Emails      json.RawMessage `json:"emails"`
	Active      json.RawMessage `json:"active"`
}

// change turns a full User resource into a change; missing attributes
// keep their values, except that PUT always sets the email.
func (in scimUserIn) change() (userChange, string) {
	var c userChange
	email := in.UserName
	if !strings.Contains(email, "@") {
		if e := primaryEmail(in.Emails); e != "" {
			email = e
		}
	}
	if email != "" {
		c.email = &email
	}
	c.externalID = in.ExternalID
	if n := displayName(in.DisplayName, in.Name); n != "" {
		c.name = &n
	}
	if len(in.Active) > 0 {
		b, ok := scimBool(in.Active)
		if !ok {
			return c, "active must be true or false"
		}
		c.active = &b
	}
	return c, ""
}

// primaryEmail picks the primary (else the first) address of an emails
// attribute.
func primaryEmail(raw json.RawMessage) string {
	var es []struct {
		Value   string `json:"value"`
		Primary any    `json:"primary"`
	}
	if json.Unmarshal(raw, &es) != nil || len(es) == 0 {
		return ""
	}
	for _, e := range es {
		if b, ok := e.Primary.(bool); ok && b {
			return e.Value
		}
		if s, ok := e.Primary.(string); ok && strings.EqualFold(s, "true") {
			return e.Value
		}
	}
	return es[0].Value
}

// displayName picks the name to show: displayName, else name.formatted,
// else given and family names.
func displayName(dn string, raw json.RawMessage) string {
	if strings.TrimSpace(dn) != "" {
		return dn
	}
	var n struct {
		Formatted  string `json:"formatted"`
		GivenName  string `json:"givenName"`
		FamilyName string `json:"familyName"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &n) != nil {
		return ""
	}
	if strings.TrimSpace(n.Formatted) != "" {
		return n.Formatted
	}
	return strings.TrimSpace(n.GivenName + " " + n.FamilyName)
}

// scimBool reads a boolean that some providers send as "True"/"False".
func scimBool(raw json.RawMessage) (bool, bool) {
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b, true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		switch strings.ToLower(s) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	}
	return false, false
}

// cleanEmail checks and lowercases an email address.
func cleanEmail(e string) (string, bool) {
	e = strings.ToLower(strings.TrimSpace(e))
	at := strings.LastIndex(e, "@")
	if at < 1 || at == len(e)-1 || len(e) > 320 || !utf8.ValidString(e) || strings.ContainsFunc(e, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", false
	}
	return e, true
}

// cleanName trims a display name to one line of at most 200 runes.
func cleanName(n string) string {
	n = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return ' '
		}
		return r
	}, strings.TrimSpace(n))
	if utf8.RuneCountInString(n) > 200 {
		n = string([]rune(n)[:200])
	}
	return strings.TrimSpace(n)
}

func (s *Server) isBootstrapAdmin(email string) bool {
	return slices.ContainsFunc(s.Cfg.Auth.BootstrapAdminEmails, func(e string) bool { return strings.EqualFold(e, email) })
}

func (s *Server) scimCreateUser(w http.ResponseWriter, r *http.Request) {
	var in scimUserIn
	if !scimRead(w, r, &in) {
		return
	}
	c, msg := in.change()
	if msg != "" {
		scimErr(w, 400, "invalidValue", msg)
		return
	}
	if c.email == nil {
		scimErr(w, 400, "invalidValue", "userName (an email address) is required")
		return
	}
	email, ok := cleanEmail(*c.email)
	if !ok {
		scimErr(w, 400, "invalidValue", "userName must be an email address")
		return
	}
	ext := ""
	if c.externalID != nil {
		ext = cleanName(*c.externalID)
	}
	name := email
	if c.name != nil && cleanName(*c.name) != "" {
		name = cleanName(*c.name)
	}
	active := c.active == nil || *c.active
	existing, err := s.Store.GetUserByEmail(r.Context(), email)
	switch {
	case err == nil && existing.DeleteAfter != nil:
		// The provider provisions someone again before their old account
		// was purged: restore it rather than fail.
		if err := s.Store.RestoreUser(r.Context(), existing.ID); err != nil {
			s.internal(w, r, err)
			return
		}
		s.audit(r, "user.restore", existing.ID, map[string]any{"via": "scim"})
		existing.Disabled, existing.DeleteAfter = false, nil
		c.email = &email
		s.scimApply(w, r, existing, c, 201)
		return
	case err == nil:
		scimErr(w, 409, "uniqueness", "a user with that userName already exists")
		return
	case !errors.Is(err, store.ErrNotFound):
		s.internal(w, r, err)
		return
	}
	role := s.Cfg.SCIM.DefaultRole
	if s.isBootstrapAdmin(email) {
		role = auth.RoleAdmin
	}
	u := &store.User{Email: email, Name: name, Role: role, Disabled: !active, SCIM: true, ExternalID: ext}
	switch err := s.Store.CreateUser(r.Context(), u); {
	case errors.Is(err, store.ErrConflict):
		scimErr(w, 409, "uniqueness", "a user with that userName already exists")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	s.audit(r, "scim.user_create", u.ID, map[string]any{"email": u.Email, "role": u.Role, "active": active})
	w.Header().Set("Location", s.scimLocation("Users", u.ID))
	scimJSON(w, 201, s.scimUser(u))
}

func (s *Server) scimPutUser(w http.ResponseWriter, r *http.Request) {
	u, ok := s.scimLoadUser(w, r)
	if !ok {
		return
	}
	var in scimUserIn
	if !scimRead(w, r, &in) {
		return
	}
	c, msg := in.change()
	if msg != "" {
		scimErr(w, 400, "invalidValue", msg)
		return
	}
	if c.email == nil {
		scimErr(w, 400, "invalidValue", "userName (an email address) is required")
		return
	}
	if c.externalID == nil {
		empty := ""
		c.externalID = &empty
	}
	s.scimApply(w, r, u, c, 200)
}

// scimPatchOp is one operation of a PATCH request.
type scimPatchOp struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

func readPatch(w http.ResponseWriter, r *http.Request) ([]scimPatchOp, bool) {
	var in struct {
		Operations []scimPatchOp `json:"Operations"`
	}
	if !scimRead(w, r, &in) {
		return nil, false
	}
	if len(in.Operations) == 0 || len(in.Operations) > 1000 {
		scimErr(w, 400, "invalidSyntax", "Operations must hold 1 to 1000 operations")
		return nil, false
	}
	return in.Operations, true
}

func (s *Server) scimPatchUser(w http.ResponseWriter, r *http.Request) {
	u, ok := s.scimLoadUser(w, r)
	if !ok {
		return
	}
	ops, ok := readPatch(w, r)
	if !ok {
		return
	}
	var c userChange
	for _, op := range ops {
		switch strings.ToLower(op.Op) {
		case "add", "replace":
		case "remove":
			if strings.EqualFold(op.Path, "externalId") {
				empty := ""
				c.externalID = &empty
			}
			continue
		default:
			scimErr(w, 400, "invalidSyntax", "op must be add, replace or remove")
			return
		}
		// Without a path the value is an object of attributes.
		if op.Path == "" {
			var in scimUserIn
			if json.Unmarshal(op.Value, &in) != nil {
				scimErr(w, 400, "invalidValue", "value must be an object of attributes")
				return
			}
			var attrs map[string]json.RawMessage
			_ = json.Unmarshal(op.Value, &attrs)
			for k, v := range attrs {
				if msg := c.set(k, v); msg != "" {
					scimErr(w, 400, "invalidValue", msg)
					return
				}
			}
			continue
		}
		if msg := c.set(op.Path, op.Value); msg != "" {
			scimErr(w, 400, "invalidValue", msg)
			return
		}
	}
	s.scimApply(w, r, u, c, 200)
}

// set applies one attribute of a PATCH. Attributes this server doesn't
// keep (title, addresses, the enterprise extension...) are ignored.
func (c *userChange) set(path string, v json.RawMessage) string {
	str := func() (string, bool) {
		var s string
		return s, json.Unmarshal(v, &s) == nil
	}
	switch p := strings.ToLower(path); {
	case p == "active":
		b, ok := scimBool(v)
		if !ok {
			return "active must be true or false"
		}
		c.active = &b
	case p == "username":
		if s, ok := str(); ok && strings.Contains(s, "@") {
			c.email = &s
		}
	case p == "emails" || strings.HasPrefix(p, "emails[") && strings.HasSuffix(p, ".value"):
		if e := primaryEmail(v); e != "" && c.email == nil {
			c.email = &e
		} else if s, ok := str(); ok && c.email == nil && strings.Contains(s, "@") {
			c.email = &s
		}
	case p == "externalid":
		if s, ok := str(); ok {
			c.externalID = &s
		}
	case p == "displayname" || p == "name.formatted":
		if s, ok := str(); ok && strings.TrimSpace(s) != "" {
			c.name = &s
		}
	case p == "name":
		if n := displayName("", v); n != "" {
			c.name = &n
		}
	}
	return ""
}

// scimApply saves a change to a user and answers with the user. Turning
// an account off signs it out at once.
func (s *Server) scimApply(w http.ResponseWriter, r *http.Request, u *store.User, c userChange, code int) {
	ctx := r.Context()
	d := map[string]any{}
	email, ext := u.Email, u.ExternalID
	if c.email != nil {
		e, ok := cleanEmail(*c.email)
		if !ok {
			scimErr(w, 400, "invalidValue", "userName must be an email address")
			return
		}
		if e != u.Email {
			d["email"] = e
		}
		email = e
	}
	if c.externalID != nil {
		ext = cleanName(*c.externalID)
	}
	if email != u.Email || ext != u.ExternalID || !u.SCIM {
		switch err := s.Store.SetUserIdentity(ctx, u.ID, email, ext, true); {
		case errors.Is(err, store.ErrConflict):
			scimErr(w, 409, "uniqueness", "another user has that userName")
			return
		case err != nil:
			s.internal(w, r, err)
			return
		}
		u.Email, u.ExternalID, u.SCIM = email, ext, true
	}
	revoke := false
	if c.name != nil {
		if n := cleanName(*c.name); n != "" && n != u.Name {
			u.Name, d["name"] = n, n
		}
	}
	if c.active != nil && *c.active == u.Disabled {
		u.Disabled = !*c.active
		d["active"] = *c.active
		revoke = u.Disabled
	}
	if err := s.Store.UpdateUser(ctx, u); err != nil {
		s.internal(w, r, err)
		return
	}
	if revoke {
		_ = s.Store.DeleteUserTokens(ctx, u.ID)
		d["tokens_revoked"] = true
	}
	if len(d) > 0 {
		s.audit(r, "scim.user_update", u.ID, d)
	}
	scimJSON(w, code, s.scimUser(u))
}

func (s *Server) scimDeleteUser(w http.ResponseWriter, r *http.Request) {
	u, ok := s.scimLoadUser(w, r)
	if !ok {
		return
	}
	at, err := s.scheduleDeletion(r, u.ID, "")
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "user.delete", u.ID, map[string]any{"delete_after": at.Format(time.RFC3339), "via": "scim"})
	w.WriteHeader(204)
}

// ---------- groups ----------

func (s *Server) scimGroup(g *store.SCIMGroup, members bool) map[string]any {
	out := map[string]any{
		"schemas": []string{scimGroupSchema}, "id": g.ID, "displayName": g.DisplayName,
		"meta": map[string]any{"resourceType": "Group", "created": g.CreatedAt.Format(time.RFC3339),
			"lastModified": g.UpdatedAt.Format(time.RFC3339), "location": s.scimLocation("Groups", g.ID)},
	}
	if g.ExternalID != "" {
		out["externalId"] = g.ExternalID
	}
	if members {
		ms := make([]map[string]string, 0, len(g.Members))
		for _, m := range g.Members {
			ms = append(ms, map[string]string{"value": m.UserID, "display": m.Email, "$ref": s.scimLocation("Users", m.UserID)})
		}
		out["members"] = ms
	}
	return out
}

// wantMembers: providers ask to leave members out of large groups.
func wantMembers(r *http.Request) bool {
	return !strings.Contains(strings.ToLower(r.URL.Query().Get("excludedAttributes")), "members")
}

func (s *Server) scimListGroups(w http.ResponseWriter, r *http.Request) {
	attr, value, ok := scimFilter(r.URL.Query().Get("filter"))
	var name, ext, id string
	switch attr {
	case "":
	case "displayname":
		name = value
	case "externalid":
		ext = value
	case "id":
		id = value
	default:
		ok = false
	}
	if !ok {
		scimErr(w, 400, "invalidFilter", `only attribute eq "value" filters on displayName, externalId or id are supported`)
		return
	}
	offset, count := scimPage(r)
	members := wantMembers(r)
	var gs []*store.SCIMGroup
	var total int
	var err error
	if id != "" {
		var g *store.SCIMGroup
		if g, err = s.Store.GetSCIMGroup(r.Context(), id, false); err == nil {
			gs, total = []*store.SCIMGroup{g}, 1
		} else if errors.Is(err, store.ErrNotFound) {
			gs, err = nil, nil
		}
	} else if attr != "" && value == "" {
		gs = nil
	} else {
		gs, total, err = s.Store.FindSCIMGroups(r.Context(), name, ext, offset, count)
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	items := make([]any, 0, len(gs))
	for _, g := range gs {
		if members {
			if g.Members, err = s.Store.SCIMGroupMembers(r.Context(), g.ID); err != nil {
				s.internal(w, r, err)
				return
			}
		}
		items = append(items, s.scimGroup(g, members))
	}
	scimList(w, total, offset, items)
}

func (s *Server) scimLoadGroup(w http.ResponseWriter, r *http.Request, members bool) (*store.SCIMGroup, bool) {
	g, err := s.Store.GetSCIMGroup(r.Context(), r.PathValue("id"), members)
	if errors.Is(err, store.ErrNotFound) {
		scimErr(w, 404, "", "group not found")
		return nil, false
	}
	if err != nil {
		s.internal(w, r, err)
		return nil, false
	}
	return g, true
}

func (s *Server) scimGetGroup(w http.ResponseWriter, r *http.Request) {
	members := wantMembers(r)
	if g, ok := s.scimLoadGroup(w, r, members); ok {
		scimJSON(w, 200, s.scimGroup(g, members))
	}
}

type scimGroupIn struct {
	DisplayName string  `json:"displayName"`
	ExternalID  *string `json:"externalId"`
	Members     *[]struct {
		Value string `json:"value"`
	} `json:"members"`
}

func (in scimGroupIn) memberIDs() []string {
	if in.Members == nil {
		return nil
	}
	var ids []string
	for _, m := range *in.Members {
		ids = append(ids, m.Value)
	}
	return ids
}

func (s *Server) scimCreateGroup(w http.ResponseWriter, r *http.Request) {
	var in scimGroupIn
	if !scimRead(w, r, &in) {
		return
	}
	name := cleanName(in.DisplayName)
	if name == "" {
		scimErr(w, 400, "invalidValue", "displayName is required")
		return
	}
	g := &store.SCIMGroup{DisplayName: name}
	if in.ExternalID != nil {
		g.ExternalID = cleanName(*in.ExternalID)
	}
	switch err := s.Store.CreateSCIMGroup(r.Context(), g); {
	case errors.Is(err, store.ErrConflict):
		scimErr(w, 409, "uniqueness", "a group with that displayName already exists")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	added, err := s.Store.AddSCIMGroupMembers(r.Context(), g.ID, in.memberIDs())
	if err != nil && !errors.Is(err, store.ErrLimit) {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "scim.group_create", g.ID, map[string]any{"name": g.DisplayName, "members": len(added)})
	if !s.scimSync(w, r, added) {
		return
	}
	g, ok := s.scimReload(w, r, g.ID)
	if !ok {
		return
	}
	w.Header().Set("Location", s.scimLocation("Groups", g.ID))
	scimJSON(w, 201, s.scimGroup(g, true))
}

func (s *Server) scimReload(w http.ResponseWriter, r *http.Request, id string) (*store.SCIMGroup, bool) {
	g, err := s.Store.GetSCIMGroup(r.Context(), id, true)
	if err != nil {
		s.internal(w, r, err)
		return nil, false
	}
	return g, true
}

func (s *Server) scimPutGroup(w http.ResponseWriter, r *http.Request) {
	g, ok := s.scimLoadGroup(w, r, true)
	if !ok {
		return
	}
	var in scimGroupIn
	if !scimRead(w, r, &in) {
		return
	}
	name := cleanName(in.DisplayName)
	if name == "" {
		scimErr(w, 400, "invalidValue", "displayName is required")
		return
	}
	ext := ""
	if in.ExternalID != nil {
		ext = cleanName(*in.ExternalID)
	}
	var want []string
	if in.Members != nil {
		want = in.memberIDs()
	} else {
		for _, m := range g.Members {
			want = append(want, m.UserID)
		}
	}
	s.scimSaveGroup(w, r, g, name, ext, want, 200)
}

// scimSaveGroup sets a group's name, external id and members, then
// updates the teams of everyone affected.
func (s *Server) scimSaveGroup(w http.ResponseWriter, r *http.Request, g *store.SCIMGroup, name, ext string, want []string, code int) {
	ctx := r.Context()
	renamed := name != g.DisplayName || ext != g.ExternalID
	if renamed {
		g.DisplayName, g.ExternalID = name, ext
		switch err := s.Store.UpdateSCIMGroup(ctx, g); {
		case errors.Is(err, store.ErrConflict):
			scimErr(w, 409, "uniqueness", "a group with that displayName already exists")
			return
		case err != nil:
			s.internal(w, r, err)
			return
		}
	}
	have := map[string]bool{}
	for _, m := range g.Members {
		have[m.UserID] = true
	}
	wantSet := map[string]bool{}
	var add, drop []string
	for _, id := range want {
		if !wantSet[id] {
			wantSet[id] = true
			if !have[id] {
				add = append(add, id)
			}
		}
	}
	for id := range have {
		if !wantSet[id] {
			drop = append(drop, id)
		}
	}
	removed, err := s.Store.RemoveSCIMGroupMembers(ctx, g.ID, drop)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	added, err := s.Store.AddSCIMGroupMembers(ctx, g.ID, add)
	if err != nil && !errors.Is(err, store.ErrLimit) {
		s.internal(w, r, err)
		return
	}
	affected := append(added, removed...)
	if renamed {
		affected = nil
		for id := range wantSet {
			affected = append(affected, id)
		}
		affected = append(affected, removed...)
	}
	if renamed || len(added)+len(removed) > 0 {
		s.audit(r, "scim.group_update", g.ID, map[string]any{"name": g.DisplayName, "added": len(added), "removed": len(removed)})
	}
	if !s.scimSync(w, r, affected) {
		return
	}
	if g, ok := s.scimReload(w, r, g.ID); ok {
		scimJSON(w, code, s.scimGroup(g, true))
	}
}

var memberPathRe = regexp.MustCompile(`(?i)^members\[\s*value\s+eq\s+("(?:[^"\\]|\\.)*")\s*\]$`)

func (s *Server) scimPatchGroup(w http.ResponseWriter, r *http.Request) {
	g, ok := s.scimLoadGroup(w, r, true)
	if !ok {
		return
	}
	ops, ok := readPatch(w, r)
	if !ok {
		return
	}
	name, ext := g.DisplayName, g.ExternalID
	set := map[string]bool{}
	for _, m := range g.Members {
		set[m.UserID] = true
	}
	members := func(v json.RawMessage) ([]string, bool) {
		var ms []struct {
			Value string `json:"value"`
		}
		if len(v) == 0 || string(v) == "null" {
			return nil, true
		}
		if json.Unmarshal(v, &ms) != nil {
			return nil, false
		}
		ids := make([]string, 0, len(ms))
		for _, m := range ms {
			ids = append(ids, m.Value)
		}
		return ids, true
	}
	for _, op := range ops {
		o, path := strings.ToLower(op.Op), strings.TrimSpace(op.Path)
		lp := strings.ToLower(path)
		switch {
		case o != "add" && o != "replace" && o != "remove":
			scimErr(w, 400, "invalidSyntax", "op must be add, replace or remove")
			return
		case path == "" && o != "remove":
			// An object of attributes.
			var in scimGroupIn
			if json.Unmarshal(op.Value, &in) != nil {
				scimErr(w, 400, "invalidValue", "value must be an object of attributes")
				return
			}
			if n := cleanName(in.DisplayName); n != "" {
				name = n
			}
			if in.ExternalID != nil {
				ext = cleanName(*in.ExternalID)
			}
			if in.Members != nil {
				if o == "replace" {
					set = map[string]bool{}
				}
				for _, id := range in.memberIDs() {
					set[id] = true
				}
			}
		case lp == "displayname" && o != "remove":
			var n string
			if json.Unmarshal(op.Value, &n) != nil || cleanName(n) == "" {
				scimErr(w, 400, "invalidValue", "displayName must be a non-empty string")
				return
			}
			name = cleanName(n)
		case lp == "externalid":
			var e string
			if o != "remove" && json.Unmarshal(op.Value, &e) != nil {
				scimErr(w, 400, "invalidValue", "externalId must be a string")
				return
			}
			ext = cleanName(e)
		case lp == "members":
			ids, ok := members(op.Value)
			if !ok {
				scimErr(w, 400, "invalidValue", "members must be a list of {value}")
				return
			}
			switch o {
			case "replace":
				set = map[string]bool{}
				fallthrough
			case "add":
				for _, id := range ids {
					set[id] = true
				}
			case "remove":
				if ids == nil {
					set = map[string]bool{} // remove every member
				}
				for _, id := range ids {
					delete(set, id)
				}
			}
		case o == "remove" && memberPathRe.MatchString(path):
			v, err := strconv.Unquote(memberPathRe.FindStringSubmatch(path)[1])
			if err != nil {
				scimErr(w, 400, "invalidPath", "invalid members filter")
				return
			}
			delete(set, v)
		default:
			scimErr(w, 400, "invalidPath", fmt.Sprintf("unsupported path %q", path))
			return
		}
	}
	want := make([]string, 0, len(set))
	for id := range set {
		want = append(want, id)
	}
	slices.Sort(want)
	s.scimSaveGroup(w, r, g, name, ext, want, 200)
}

func (s *Server) scimDeleteGroup(w http.ResponseWriter, r *http.Request) {
	g, ok := s.scimLoadGroup(w, r, false)
	if !ok {
		return
	}
	users, err := s.Store.DeleteSCIMGroup(r.Context(), g.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "scim.group_delete", g.ID, map[string]any{"name": g.DisplayName, "members": len(users)})
	if s.scimSync(w, r, users) {
		w.WriteHeader(204)
	}
}

// ---------- teams and roles from SCIM groups ----------

// scimSync updates the linked teams, and with scim.role_mapping the role,
// of each user whose SCIM groups changed. It writes an error and returns
// false if that fails.
func (s *Server) scimSync(w http.ResponseWriter, r *http.Request, userIDs []string) bool {
	ctx := r.Context()
	seen := map[string]bool{}
	for _, uid := range userIDs {
		if seen[uid] {
			continue
		}
		seen[uid] = true
		keys, err := s.Store.UserSCIMGroupKeys(ctx, uid)
		if err == nil {
			var added, removed []store.TeamChange
			if added, removed, err = s.Store.SyncGroupTeams(ctx, uid, keys, store.TeamSourceSCIM); err == nil && len(added)+len(removed) > 0 {
				s.audit(r, "team.sync", uid, map[string]any{"source": store.TeamSourceSCIM, "added": added, "removed": removed})
			}
		}
		if err == nil {
			err = s.scimRole(r, uid, keys)
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.internal(w, r, err)
			return false
		}
	}
	return true
}

// scimRole sets a user's role from scim.role_mapping: the highest role
// their groups map to, else scim.default_role. Bootstrap administrators
// stay administrators. A change signs the user out, as an admin's role
// change does.
func (s *Server) scimRole(r *http.Request, uid string, keys []string) error {
	mapping := s.Cfg.SCIM.RoleMapping
	if len(mapping) == 0 {
		return nil
	}
	u, err := s.Store.GetUser(r.Context(), uid)
	if err != nil {
		return err
	}
	rank := map[string]int{auth.RoleViewer: 1, auth.RoleOperator: 2, auth.RoleAdmin: 3}
	role := s.Cfg.SCIM.DefaultRole
	for _, k := range keys {
		if m, ok := mapping[k]; ok && rank[m] > rank[role] {
			role = m
		}
	}
	if s.isBootstrapAdmin(u.Email) {
		role = auth.RoleAdmin
	}
	if role == u.Role {
		return nil
	}
	from := u.Role
	u.Role = role
	if err := s.Store.UpdateUser(r.Context(), u); err != nil {
		return err
	}
	_ = s.Store.DeleteUserTokens(r.Context(), uid)
	s.audit(r, "scim.user_update", uid, map[string]any{"role": role, "from": from, "tokens_revoked": true})
	return nil
}

// fillTeamFromSCIM gives a team just linked to a group the members that
// group has in SCIM, so it doesn't stay empty until the next change.
func (s *Server) fillTeamFromSCIM(r *http.Request, t *store.Team) error {
	if !s.Cfg.SCIM.Enabled || t.SSOGroup == "" {
		return nil
	}
	users, err := s.Store.SCIMGroupUsers(r.Context(), t.SSOGroup)
	if err != nil {
		return err
	}
	for _, uid := range users {
		if err := s.Store.AddTeamMember(r.Context(), t.ID, uid, store.TeamSourceSCIM); err != nil {
			return err
		}
	}
	return nil
}

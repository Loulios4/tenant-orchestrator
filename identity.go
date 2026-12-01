package main

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// The orchestrator does not authenticate anyone itself. For every request
// Traefik first asks Authentik (ForwardAuth). Authentik answers with
// X-Authentik-* headers and Traefik overwrites whatever the client sent
// under those names. The orchestrator trusts these headers on two
// conditions, both guaranteed by the deployment:
//
//  1. only Traefik can reach the orchestrator over the network;
//  2. every header read here is in TrustedHeaders, and exactly this list is
//     given to Traefik as authResponseHeaders (see routes.go).

const (
	headerUID      = "X-Authentik-Uid"
	headerUsername = "X-Authentik-Username"
	// "<uuid>=<url-encoded name>|..." produced by a scope mapping in
	// Authentik (deploy/authentik). Names can change, UUIDs cannot.
	headerGroups = "X-Authentik-Group-Ids"
)

// TrustedHeaders is the complete list of headers identity is read from.
var TrustedHeaders = []string{headerUID, headerUsername, headerGroups}

// Group is one group the user belongs to.
type Group struct {
	ID   string // stable UUID
	Name string
}

// User is the signed-in person of a request.
type User struct {
	UID      string // stable ID; does not change when the user is renamed
	Username string
	Groups   []Group
}

// UserFromHeaders extracts the identity. ok is false when the request did
// not pass through the Authentik check.
func UserFromHeaders(h http.Header) (u User, ok bool) {
	u = User{UID: h.Get(headerUID), Username: h.Get(headerUsername)}
	if u.UID == "" || u.Username == "" {
		return User{}, false
	}
	for _, part := range strings.Split(h.Get(headerGroups), "|") {
		id, encoded, found := strings.Cut(part, "=")
		if !found || id == "" {
			continue
		}
		name, err := url.QueryUnescape(encoded)
		if err != nil || name == "" {
			name = id
		}
		u.Groups = append(u.Groups, Group{ID: id, Name: name})
	}
	return u, true
}

// InGroup reports membership by stable group ID.
func (u User) InGroup(id string) bool {
	return slices.ContainsFunc(u.Groups, func(g Group) bool { return g.ID == id })
}

// ------------------------------------------------------------ access rules
//
// All rules live here. They are pure functions: facts in, decision out,
// no database or network. That keeps them in one place and easy to test.

// Owner is a possible owner of an instance: a user or a group.
type Owner struct {
	Kind string // "user" or "group"
	ID   string // user UID or group UUID
	Name string // user name or group name
}

// Owners lists on whose behalf the user may open the application:
// personally, and for each of the user's groups.
func Owners(u User, app App) []Owner {
	var owners []Owner
	if app.Personal {
		owners = append(owners, Owner{Kind: "user", ID: u.UID, Name: u.Username})
	}
	if app.Group {
		for _, g := range u.Groups {
			owners = append(owners, Owner{Kind: "group", ID: g.ID, Name: g.Name})
		}
	}
	return owners
}

// IsOwner reports whether the user owns the instance personally or is a
// member of the group that owns it. Compared by stable IDs, never by names.
func IsOwner(u User, inst Instance) bool {
	switch inst.OwnerKind {
	case "user":
		return inst.OwnerID == u.UID
	case "group":
		return u.InGroup(inst.OwnerID)
	}
	return false
}

// CanDelete decides whether the user may delete the instance with its data.
// A group instance is shared, so one member must not erase it for everyone;
// only personal instances can be deleted from the portal.
func CanDelete(u User, inst Instance) bool {
	return inst.OwnerKind == "user" && inst.OwnerID == u.UID
}

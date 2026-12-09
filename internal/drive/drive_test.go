package drive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
	proton "github.com/henrybear327/go-proton-api"
)

// TestKeyringRetriesAfterTransientFailure checks a failed unlock is never cached: the node must
// retry on the next call instead of staying poisoned until its listing expires.
func TestKeyringRetriesAfterTransientFailure(t *testing.T) {
	n := &Node{Link: proton.Link{LinkID: "l1"}, client: &Client{}}

	calls := 0
	want := &crypto.KeyRing{}
	orig := getKeyRing
	getKeyRing = func(link proton.Link, parentKR, addrKR *crypto.KeyRing) (*crypto.KeyRing, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("transient failure")
		}
		return want, nil
	}
	defer func() { getKeyRing = orig }()

	if _, err := n.Keyring(); err == nil {
		t.Fatal("first call should return the transient failure")
	}

	kr, err := n.Keyring()
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if kr != want {
		t.Errorf("kr = %v, want %v", kr, want)
	}
	if calls != 2 {
		t.Errorf("getKeyRing called %d times, want 2: the failure must not be cached", calls)
	}
}

// TestAttrsKnown checks that AttrsKnown reflects whether ResolveAttrs has successfully decrypted
// the XAttr: false for a freshly listed node (still using encrypted size), true after resolution.
func TestAttrsKnown(t *testing.T) {
	n := &Node{Link: proton.Link{LinkID: "l1"}, client: &Client{}, size: 999}

	if n.AttrsKnown() {
		t.Fatal("freshly created node should not have attrs known")
	}

	// Simulate a successful resolution.
	n.attrMu.Lock()
	n.attrsKnown = true
	n.size = 100
	n.attrMu.Unlock()

	if !n.AttrsKnown() {
		t.Fatal("node should have attrs known after resolution")
	}
	if got := n.Size(); got != 100 {
		t.Errorf("Size() = %d, want 100", got)
	}
}

// TestFillXAttrs serves the volume-based link metadata and checks that fillXAttrs fills in the
// XAttr of exactly the file links that lack one, skips a file whose revision moved on, and asks
// for at most linksBatch links per request.
func TestFillXAttrs(t *testing.T) {
	file := func(id, rev, xattr string) proton.Link {
		return proton.Link{
			LinkID:         id,
			Type:           proton.LinkTypeFile,
			FileProperties: &proton.FileProperties{ActiveRevision: proton.RevisionMetadata{ID: rev, XAttr: xattr}},
		}
	}

	links := []proton.Link{
		file("a", "rev-a", ""),
		file("b", "rev-b", "already"),
		{LinkID: "dir", Type: proton.LinkTypeFolder},
		file("moved", "rev-old", ""),
	}
	for i := range 150 {
		links = append(links, file(fmt.Sprintf("bulk-%d", i), "rev", ""))
	}

	var requests [][]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/drive/v2/volumes/vol/links" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		var req linksReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		requests = append(requests, req.LinkIDs)

		type rev struct{ RevisionID, XAttr string }
		type entry struct {
			Link struct{ LinkID string }
			File struct{ ActiveRevision rev }
		}
		var res struct{ Links []entry }
		for _, id := range req.LinkIDs {
			e := entry{}
			e.Link.LinkID = id
			e.File.ActiveRevision = rev{RevisionID: "rev", XAttr: "x-" + id}
			switch id {
			case "a":
				e.File.ActiveRevision.RevisionID = "rev-a"
			case "moved":
				e.File.ActiveRevision.RevisionID = "rev-new"
			}
			res.Links = append(res.Links, e)
		}
		_ = json.NewEncoder(w).Encode(res)
	}))
	defer server.Close()

	c := &Client{apiURL: server.URL, volumeID: "vol", tokenSource: func() (string, string) { return "uid", "access" }}
	c.fillXAttrs(context.Background(), links)

	if len(requests) != 2 || len(requests[0]) != linksBatch || len(requests[1]) != 152-linksBatch {
		t.Errorf("request sizes = %d requests %v, want 2 of %d and %d", len(requests), lens(requests), linksBatch, 152-linksBatch)
	}
	for _, ids := range requests {
		for _, id := range ids {
			if id == "b" || id == "dir" {
				t.Errorf("asked for %q, which needs no XAttr", id)
			}
		}
	}

	if got := links[0].FileProperties.ActiveRevision.XAttr; got != "x-a" {
		t.Errorf("a: XAttr = %q, want x-a", got)
	}
	if got := links[1].FileProperties.ActiveRevision.XAttr; got != "already" {
		t.Errorf("b: XAttr = %q, want it left alone", got)
	}
	if got := links[3].FileProperties.ActiveRevision.XAttr; got != "" {
		t.Errorf("moved: XAttr = %q, want none for a revision that changed", got)
	}
	if got := links[len(links)-1].FileProperties.ActiveRevision.XAttr; got != "x-bulk-149" {
		t.Errorf("last bulk file: XAttr = %q, want x-bulk-149", got)
	}
}

func lens(batches [][]string) []int {
	out := make([]int, len(batches))
	for i, b := range batches {
		out[i] = len(b)
	}
	return out
}

// TestFillXAttrsFailureKeepsListing checks that a failed metadata request leaves the links as
// they were, so the listing still works with encrypted sizes.
func TestFillXAttrsFailureKeepsListing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"Code":2000,"Error":"nope"}`))
	}))
	defer server.Close()

	links := []proton.Link{{
		LinkID:         "a",
		Type:           proton.LinkTypeFile,
		FileProperties: &proton.FileProperties{ActiveRevision: proton.RevisionMetadata{ID: "rev"}},
	}}

	c := &Client{apiURL: server.URL, volumeID: "vol", tokenSource: func() (string, string) { return "uid", "access" }}
	c.fillXAttrs(context.Background(), links)

	if got := links[0].FileProperties.ActiveRevision.XAttr; got != "" {
		t.Errorf("XAttr = %q after a failed request, want none", got)
	}
}

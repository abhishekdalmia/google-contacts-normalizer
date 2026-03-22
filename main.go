// Command google-contacts normalizes Google Contacts names: full name lowercased in givenName only.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/api/people/v1"
)

// readSourceMask for Get/batchUpdateContacts. Do not include READ_SOURCE_TYPE_OTHER_CONTACT:
// the API returns 400 "Cannot request source READ_SOURCE_TYPE_OTHER_CONTACT" for people/*
// contact reads (Other contacts use a different surface).
var readSourceMask = []string{
	"READ_SOURCE_TYPE_CONTACT",
	"READ_SOURCE_TYPE_DOMAIN_CONTACT",
}

const scope = people.ContactsScope

var updatableSourceTypes = map[string]bool{
	"CONTACT":        true,
	"DOMAIN_CONTACT": true,
	"OTHER_CONTACT":  true,
}

func main() {
	credentialsPath := flag.String("credentials", "credentials.json", "path to OAuth2 client credentials JSON from Google Cloud")
	tokenPath := flag.String("token", "token.json", "path to read/write OAuth2 token cache")
	dryRun := flag.Bool("dry-run", false, "print proposed changes for all contacts and exit (no prompts, no updates)")
	flag.Parse()

	ctx := context.Background()

	b, err := os.ReadFile(*credentialsPath)
	if err != nil {
		log.Fatalf("read credentials: %v", err)
	}
	oauthConfig, err := google.ConfigFromJSON(b, scope)
	if err != nil {
		log.Fatalf("parse oauth config: %v", err)
	}

	httpClient, err := clientFromToken(ctx, oauthConfig, *tokenPath)
	if err != nil {
		log.Fatalf("oauth: %v", err)
	}

	svc, err := people.NewService(ctx, option.WithHTTPClient(httpClient))
	if err != nil {
		log.Fatalf("people service: %v", err)
	}

	contacts, err := listAllContacts(ctx, svc)
	if err != nil {
		log.Fatalf("list contacts: %v", err)
	}

	pending := contactsNeedingNormalization(contacts)
	totalToNormalize := len(pending)
	if *dryRun {
		fmt.Printf("Contacts to process: %d\n\n", totalToNormalize)
		runDryRun(contacts)
		return
	}

	fmt.Printf("Contacts to process: %d\n\n", totalToNormalize)

	r := bufio.NewReader(os.Stdin)
	autoApply := false
	for i, p := range pending {
		contactName := pickContactName(p.Names)
		primForDisplay := pickNameForContactOps(p.Names)
		full := deriveFullName(primForDisplay)
		target := strings.ToLower(strings.TrimSpace(full))

		if !autoApply {
			fmt.Println(strings.Repeat("-", 60))
			fmt.Printf("Resource: %s\n", p.ResourceName)
			fmt.Printf("Derived full name (for target): %q → lowercase target %q\n", full, target)
			if contactName != nil {
				fmt.Printf("Contact-backed name fields: givenName=%q middleName=%q familyName=%q unstructuredName=%q\n",
					strings.TrimSpace(contactName.GivenName),
					strings.TrimSpace(contactName.MiddleName),
					strings.TrimSpace(contactName.FamilyName),
					strings.TrimSpace(contactName.UnstructuredName),
				)
			} else {
				fmt.Println("(No CONTACT-sourced name row; update uses contact source metadata only.)")
			}
			fmt.Printf("Proposed: only givenName=%q (other name fields cleared)\n", target)
			fmt.Print("Apply? [y]es / [s]kip / [q]uit / [a]pply this and all remaining: ")
			line, err := r.ReadString('\n')
			if err != nil {
				log.Fatalf("read stdin: %v", err)
			}
			line = strings.TrimSpace(strings.ToLower(line))
			switch line {
			case "q", "quit":
				fmt.Println("Exiting.")
				return
			case "s", "skip", "":
				fmt.Println("Skipped.")
				continue
			case "a", "all":
				autoApply = true
			case "y", "yes":
				// apply below
			default:
				fmt.Println("Unrecognized input; skipping.")
				continue
			}
		}

		if err := updateContactName(ctx, svc, p, target); err != nil {
			log.Printf("update failed for %s: %v", p.ResourceName, err)
			continue
		}
		ok, detail, verr := verifyContactNormalized(ctx, svc, p.ResourceName, target)
		if verr != nil {
			fmt.Fprintf(os.Stderr, "WARNING: could not re-fetch to verify %s: %v\n", p.ResourceName, verr)
			continue
		}
		if ok {
			remaining := totalToNormalize - i - 1
			fmt.Printf("Updated and verified %s — %s\n", p.ResourceName, detail)
			fmt.Printf("Remaining to process: %d\n", remaining)
		} else {
			fmt.Fprintf(os.Stderr, "WARNING: update returned success but verification failed for %s\n  %s\n", p.ResourceName, detail)
		}
	}
	fmt.Println("Done.")
}

// contactsNeedingNormalization returns contacts that need a normalization update, in list order:
// updatable source, non-empty derived target, and needsConversion.
func contactsNeedingNormalization(contacts []*people.Person) []*people.Person {
	var out []*people.Person
	for _, p := range contacts {
		if !hasUpdatableContactSource(p) {
			continue
		}
		contactName := pickContactName(p.Names)
		primForDisplay := pickNameForContactOps(p.Names)
		full := deriveFullName(primForDisplay)
		target := strings.ToLower(strings.TrimSpace(full))
		if target == "" {
			continue
		}
		if needsConversion(contactName, target) {
			out = append(out, p)
		}
	}
	return out
}

func runDryRun(contacts []*people.Person) {
	for _, p := range contacts {
		if !hasUpdatableContactSource(p) {
			continue
		}
		contactName := pickContactName(p.Names)
		primForDisplay := pickNameForContactOps(p.Names)
		full := deriveFullName(primForDisplay)
		target := strings.ToLower(strings.TrimSpace(full))
		if target == "" {
			fmt.Printf("[skip] %s — no usable name\n", p.ResourceName)
			continue
		}
		if !needsConversion(contactName, target) {
			fmt.Printf("[ok]   %s — already compliant: full name only in givenName and lowercase (%q)\n", p.ResourceName, target)
			continue
		}
		fmt.Printf("[plan] %s\n  from: %q\n  to:   %q (givenName only)\n", p.ResourceName, full, target)
	}
}

// isRateLimitError reports Google People API HTTP 429 (quota / critical read limits).
func isRateLimitError(err error) bool {
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && gerr.Code == http.StatusTooManyRequests
}

func sleepRateLimit(ctx context.Context) error {
	log.Printf("People API rate limit (429); waiting 1 minute before retry...")
	t := time.NewTimer(1 * time.Minute)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// doWithRateLimitRetry runs op until it succeeds or returns a non-429 error.
func doWithRateLimitRetry(ctx context.Context, op func() error) error {
	for {
		err := op()
		if err == nil {
			return nil
		}
		if !isRateLimitError(err) {
			return err
		}
		if err := sleepRateLimit(ctx); err != nil {
			return err
		}
	}
}

func listAllContacts(ctx context.Context, svc *people.Service) ([]*people.Person, error) {
	var out []*people.Person
	pageToken := ""
	for {
		call := svc.People.Connections.List("people/me").
			PersonFields("names,metadata").
			PageSize(1000).
			SortOrder("FIRST_NAME_ASCENDING").
			PageToken(pageToken)
		var resp *people.ListConnectionsResponse
		err := doWithRateLimitRetry(ctx, func() error {
			var e error
			resp, e = call.Context(ctx).Do()
			return e
		})
		if err != nil {
			return nil, err
		}
		out = append(out, resp.Connections...)
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return out, nil
}

func hasUpdatableContactSource(p *people.Person) bool {
	if p.Metadata == nil {
		return false
	}
	for _, s := range p.Metadata.Sources {
		if s != nil && updatableSourceTypes[s.Type] {
			return true
		}
	}
	return false
}

func contactSourcesForUpdate(p *people.Person) []*people.Source {
	var out []*people.Source
	for _, s := range p.Metadata.Sources {
		if s == nil || !updatableSourceTypes[s.Type] {
			continue
		}
		out = append(out, &people.Source{
			Etag: s.Etag,
			Id:   s.Id,
			Type: s.Type,
		})
	}
	return out
}

func pickPrimaryName(names []*people.Name) *people.Name {
	if len(names) == 0 {
		return nil
	}
	for _, n := range names {
		if n != nil && n.Metadata != nil && n.Metadata.Primary {
			return n
		}
	}
	return names[0]
}

// pickContactName returns the Name entry backed by CONTACT / DOMAIN_CONTACT /
// OTHER_CONTACT. updateContact only mutates that source; PROFILE names must not be used.
func pickContactName(names []*people.Name) *people.Name {
	for _, n := range names {
		if n == nil || n.Metadata == nil || n.Metadata.Source == nil {
			continue
		}
		if updatableSourceTypes[n.Metadata.Source.Type] {
			return n
		}
	}
	return nil
}

// pickNameForContactOps prefers the contact-backed name; falls back to primary for edge cases.
func pickNameForContactOps(names []*people.Name) *people.Name {
	if n := pickContactName(names); n != nil {
		return n
	}
	return pickPrimaryName(names)
}

func sanitizeNameMetadata(m *people.FieldMetadata) *people.FieldMetadata {
	if m == nil {
		return nil
	}
	out := &people.FieldMetadata{SourcePrimary: m.SourcePrimary}
	if m.Source != nil {
		out.Source = &people.Source{
			Type: m.Source.Type,
			Id:   m.Source.Id,
		}
	}
	return out
}

func deriveFullName(n *people.Name) string {
	if n == nil {
		return ""
	}
	if strings.TrimSpace(n.DisplayName) != "" {
		return strings.TrimSpace(n.DisplayName)
	}
	if strings.TrimSpace(n.UnstructuredName) != "" {
		return strings.TrimSpace(n.UnstructuredName)
	}
	var parts []string
	for _, p := range []string{n.GivenName, n.MiddleName, n.FamilyName} {
		p = strings.TrimSpace(p)
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " ")
}

// needsConversion evaluates the CONTACT-backed name row (not PROFILE). If n is nil
// (no contact name object), we treat it as needing an update when target is non-empty.
func needsConversion(contactName *people.Name, target string) bool {
	if target == "" {
		return false
	}
	if contactName == nil {
		return true
	}
	n := contactName
	if !otherNameFieldsEmpty(n) {
		return true
	}
	g := strings.TrimSpace(n.GivenName)
	if strings.ToLower(g) != target {
		return true
	}
	if g != target {
		return true
	}
	return false
}

// unstructuredNameConflicts reports a non-empty unstructured name that differs from givenName.
// Google often duplicates the full name in both givenName and unstructuredName; that is not a conflict.
func unstructuredNameConflicts(n *people.Name) bool {
	u := strings.TrimSpace(n.UnstructuredName)
	if u == "" {
		return false
	}
	g := strings.TrimSpace(n.GivenName)
	return !strings.EqualFold(u, g)
}

func otherNameFieldsEmpty(n *people.Name) bool {
	empty := func(s string) bool { return strings.TrimSpace(s) == "" }
	if !empty(n.FamilyName) || !empty(n.MiddleName) ||
		!empty(n.HonorificPrefix) || !empty(n.HonorificSuffix) {
		return false
	}
	if unstructuredNameConflicts(n) {
		return false
	}
	if !empty(n.PhoneticFamilyName) || !empty(n.PhoneticFullName) || !empty(n.PhoneticGivenName) ||
		!empty(n.PhoneticHonorificPrefix) || !empty(n.PhoneticHonorificSuffix) || !empty(n.PhoneticMiddleName) {
		return false
	}
	return true
}

func buildNamePatch(target string, p *people.Person, useNullClears bool) *people.Name {
	prim := pickContactName(p.Names)
	if prim == nil {
		prim = pickPrimaryName(p.Names)
	}
	n := &people.Name{GivenName: target}
	switch {
	case prim != nil && prim.Metadata != nil:
		n.Metadata = sanitizeNameMetadata(prim.Metadata)
	case len(contactSourcesForUpdate(p)) > 0:
		s := contactSourcesForUpdate(p)[0]
		n.Metadata = &people.FieldMetadata{
			Source: &people.Source{Type: s.Type, Id: s.Id},
		}
	}
	if useNullClears {
		// Explicit JSON null clears (some accounts need this after a minimal replace).
		n.NullFields = []string{
			"FamilyName", "MiddleName", "HonorificPrefix", "HonorificSuffix",
			"UnstructuredName",
			"PhoneticFamilyName", "PhoneticFullName", "PhoneticGivenName",
			"PhoneticHonorificPrefix", "PhoneticHonorificSuffix", "PhoneticMiddleName",
		}
	}
	return n
}

func buildUpdatePerson(p *people.Person, target string, useNullClears bool) *people.Person {
	sources := contactSourcesForUpdate(p)
	return &people.Person{
		ResourceName: p.ResourceName,
		Etag:         p.Etag,
		Metadata: &people.PersonMetadata{
			Sources: sources,
		},
		Names: []*people.Name{buildNamePatch(target, p, useNullClears)},
	}
}

// getContactPerson fetches the contact with CONTACT-scoped data only (fresh etags, correct names[]).
func getContactPerson(ctx context.Context, svc *people.Service, resourceName string) (*people.Person, error) {
	var person *people.Person
	err := doWithRateLimitRetry(ctx, func() error {
		var e error
		person, e = svc.People.Get(resourceName).
			PersonFields("names,metadata").
			Sources(readSourceMask...).
			Context(ctx).
			Do()
		return e
	})
	return person, err
}

func contactNameStillHasSurname(p *people.Person) bool {
	cn := pickContactName(p.Names)
	if cn == nil {
		return false
	}
	return strings.TrimSpace(cn.FamilyName) != ""
}

func applyBatchNameUpdate(ctx context.Context, svc *people.Service, fresh *people.Person, target string, useNullClears bool) (*people.BatchUpdateContactsResponse, error) {
	if len(contactSourcesForUpdate(fresh)) == 0 {
		return nil, errors.New("no contact sources with etag for update")
	}
	person := buildUpdatePerson(fresh, target, useNullClears)
	req := &people.BatchUpdateContactsRequest{
		Contacts: map[string]people.Person{
			fresh.ResourceName: *person,
		},
		UpdateMask: "names",
		ReadMask:   "names,metadata",
		Sources:    readSourceMask,
	}
	var resp *people.BatchUpdateContactsResponse
	err := doWithRateLimitRetry(ctx, func() error {
		var e error
		resp, e = svc.People.BatchUpdateContacts(req).Context(ctx).Do()
		return e
	})
	return resp, err
}

func updateContactName(ctx context.Context, svc *people.Service, p *people.Person, target string) error {
	fresh, err := getContactPerson(ctx, svc, p.ResourceName)
	if err != nil {
		return fmt.Errorf("get contact before update: %w", err)
	}
	// First try: replace entire `names` singleton with only givenName + metadata (proto clear semantics).
	resp, err := applyBatchNameUpdate(ctx, svc, fresh, target, false)
	if err != nil {
		return err
	}
	if err := checkBatchUpdateStatus(resp); err != nil {
		return err
	}
	// If surname survived, retry once with explicit JSON null clears on subfields.
	if pr, ok := firstBatchPerson(resp); ok && contactNameStillHasSurname(pr) {
		fresh2, err2 := getContactPerson(ctx, svc, p.ResourceName)
		if err2 != nil {
			return fmt.Errorf("re-get after partial update: %w", err2)
		}
		resp2, err2 := applyBatchNameUpdate(ctx, svc, fresh2, target, true)
		if err2 != nil {
			return fmt.Errorf("retry with null field clears: %w", err2)
		}
		if err2 := checkBatchUpdateStatus(resp2); err2 != nil {
			return err2
		}
	}
	return nil
}

func checkBatchUpdateStatus(resp *people.BatchUpdateContactsResponse) error {
	if resp == nil {
		return errors.New("batch update: nil response")
	}
	if len(resp.UpdateResult) == 0 {
		return errors.New("batch update: empty updateResult")
	}
	for _, pr := range resp.UpdateResult {
		if pr.Status != nil && pr.Status.Code != 0 {
			return fmt.Errorf("API returned status code %d: %s", pr.Status.Code, pr.Status.Message)
		}
	}
	return nil
}

// verifyContactNormalized re-fetches the contact and checks the CONTACT name row matches
// the expected rule (full string in givenName only, lowercase). Call after a successful update.
func verifyContactNormalized(ctx context.Context, svc *people.Service, resourceName, target string) (ok bool, detail string, err error) {
	fresh, err := getContactPerson(ctx, svc, resourceName)
	if err != nil {
		return false, "", err
	}
	cn := pickContactName(fresh.Names)
	if cn == nil {
		return false, "no CONTACT-sourced name row in API response after update", nil
	}
	if !needsConversion(cn, target) {
		return true, fmt.Sprintf("CONTACT name: givenName=%q (surname and other parts cleared)", strings.TrimSpace(cn.GivenName)), nil
	}
	return false, fmt.Sprintf("CONTACT name still not normalized — givenName=%q familyName=%q middleName=%q unstructuredName=%q (expected givenName only %q)",
		strings.TrimSpace(cn.GivenName),
		strings.TrimSpace(cn.FamilyName),
		strings.TrimSpace(cn.MiddleName),
		strings.TrimSpace(cn.UnstructuredName),
		target,
	), nil
}

func firstBatchPerson(resp *people.BatchUpdateContactsResponse) (*people.Person, bool) {
	if resp == nil {
		return nil, false
	}
	for _, pr := range resp.UpdateResult {
		if pr.Person != nil {
			return pr.Person, true
		}
	}
	return nil, false
}

func clientFromToken(ctx context.Context, config *oauth2.Config, tokenPath string) (*http.Client, error) {
	tok, err := readToken(tokenPath)
	if err != nil {
		tok, err = obtainToken(ctx, config)
		if err != nil {
			return nil, err
		}
		if err := saveToken(tokenPath, tok); err != nil {
			return nil, err
		}
	}
	return config.Client(ctx, tok), nil
}

func readToken(path string) (*oauth2.Token, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var tok oauth2.Token
	if err := json.Unmarshal(b, &tok); err != nil {
		return nil, err
	}
	return &tok, nil
}

func saveToken(path string, tok *oauth2.Token) error {
	b, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0600)
}

func obtainToken(ctx context.Context, config *oauth2.Config) (*oauth2.Token, error) {
	u, err := url.Parse(config.RedirectURL)
	if err != nil {
		return nil, fmt.Errorf("redirect URL: %w", err)
	}
	addr := u.Host
	if !strings.Contains(addr, ":") {
		switch u.Scheme {
		case "https":
			addr = net.JoinHostPort(addr, "443")
		default:
			addr = net.JoinHostPort(addr, "80")
		}
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", addr, err)
	}
	defer listener.Close()

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	path := u.Path
	if path == "" {
		path = "/"
	}
	mux := http.NewServeMux()
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("error") != "" {
			errCh <- fmt.Errorf("oauth error: %s %s", r.URL.Query().Get("error"), r.URL.Query().Get("error_description"))
			http.Error(w, "authorization failed", http.StatusBadRequest)
			return
		}
		code := r.URL.Query().Get("code")
		if code == "" {
			errCh <- errors.New("authorization response missing code")
			http.Error(w, "missing code", http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, "<html><body><p>Authorization successful. You can close this window.</p></body></html>")
		codeCh <- code
	})
	srv := &http.Server{Handler: mux}
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	authURL := config.AuthCodeURL("state", oauth2.AccessTypeOffline, oauth2.SetAuthURLParam("prompt", "consent"))
	fmt.Fprintf(os.Stderr, "Open this URL in your browser to authorize the app:\n\n%s\n\n", authURL)

	select {
	case err := <-errCh:
		_ = srv.Shutdown(context.Background())
		return nil, err
	case code := <-codeCh:
		_ = srv.Shutdown(context.Background())
		return config.Exchange(ctx, code)
	case <-ctx.Done():
		_ = srv.Shutdown(context.Background())
		return nil, ctx.Err()
	}
}

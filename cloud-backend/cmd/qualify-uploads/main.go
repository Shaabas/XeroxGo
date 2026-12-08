package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
)

const (
	bucket        = "xeroxgo-documents"
	projectOrigin = "https://ftqtagndujzquonpjmfx.supabase.co"
	maxBody       = 8192
)

type run struct {
	id, secret, origin string
	tus                *url.URL
	client             *http.Client
	out                io.Writer
	mu                 sync.Mutex
}
type event struct {
	At             time.Time  `json:"utc"`
	Step           string     `json:"step"`
	HTTP           int        `json:"http,omitempty"`
	ProviderStatus int        `json:"provider_status,omitempty"`
	AuthResult     string     `json:"auth_result,omitempty"`
	Offset         *int64     `json:"offset,omitempty"`
	Length         *int64     `json:"length,omitempty"`
	Bytes          int        `json:"bytes,omitempty"`
	SHA            string     `json:"sha256,omitempty"`
	Issued         *time.Time `json:"issued_utc,omitempty"`
	Expires        *time.Time `json:"expires_utc,omitempty"`
}
type result struct {
	event
	header http.Header
	body   []byte
}
type expiryState struct {
	Run      string
	Token    string
	Resource string
	Offset   int
	Expires  time.Time
}

func (r *run) log(e event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	_ = json.NewEncoder(r.out).Encode(e)
}

func number(v string) *int64 {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return nil
	}
	return &n
}

func (r *run) request(ctx context.Context, step, method, target string, headers http.Header, data []byte) (result, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(data))
	if err != nil {
		return result{}, fmt.Errorf("%s: request construction failed", step)
	}
	req.Header = headers
	resp, err := r.client.Do(req)
	if err != nil {
		return result{}, fmt.Errorf("%s: transport failed", step)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	e := event{At: time.Now().UTC(), Step: step, HTTP: resp.StatusCode, Offset: number(resp.Header.Get("Upload-Offset")), Length: number(resp.Header.Get("Upload-Length"))}
	if err != nil || len(body) > maxBody {
		r.log(e)
		return result{}, fmt.Errorf("%s: response exceeds evidence limit or failed to read", step)
	}
	if resp.StatusCode >= 400 {
		var failure struct {
			Status  json.RawMessage `json:"statusCode"`
			Code    string          `json:"code"`
			Error   string          `json:"error"`
			Message string          `json:"message"`
		}
		if json.Unmarshal(body, &failure) == nil {
			if n := number(strings.Trim(string(failure.Status), "\"")); n != nil && *n >= 400 && *n <= 599 {
				e.ProviderStatus = int(*n)
			}
			message := strings.ToLower(failure.Message)
			switch {
			case failure.Code == "ExpiredToken", strings.Contains(message, "jwt expired"), strings.Contains(message, "token has expired"),
				strings.Contains(message, "claim timestamp check failed") && strings.Contains(message, "\"exp\""):
				e.AuthResult = "expired"
			case e.ProviderStatus == 401, e.ProviderStatus == 403, failure.Code == "AccessDenied", failure.Error == "Unauthorized":
				e.AuthResult = "denied"
			}
		}
	}

	if method == http.MethodGet && resp.StatusCode == http.StatusOK {
		e.SHA = checksum(body)
		e.Bytes = len(body)
	}
	r.log(e)
	return result{event: e, header: resp.Header, body: body}, nil
}

func checksum(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func syntheticPDF(label byte) []byte {
	pdf := fmt.Sprintf("%%PDF-1.4\n%% synthetic %c\n", label)
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 72 72] >>",
	}
	offsets := make([]int, len(objects))
	for i, obj := range objects {
		offsets[i] = len(pdf)
		pdf += fmt.Sprintf("%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := len(pdf)
	pdf += "xref\n0 4\n0000000000 65535 f \n"
	for _, n := range offsets {
		pdf += fmt.Sprintf("%010d 00000 n \n", n)
	}
	return []byte(pdf + fmt.Sprintf("trailer\n<< /Size 4 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref))
}

func validRunID(id string) bool {
	_, err := hex.DecodeString(id)
	return err == nil && len(id) == 24 && strings.ToLower(id) == id
}

func (r *run) key(name string) (string, error) {
	if !validRunID(r.id) || (name != "race.pdf" && name != "expiry.pdf") {
		return "", ErrQualificationScope
	}
	key := QualificationPrefixRoot + "/" + r.id + "/" + name
	return key, ValidateQualificationKey(r.id, key)
}

func (r *run) service(ctx context.Context, step, method, name string, sign bool) (result, error) {
	key, err := r.key(name)
	if err != nil {
		return result{}, err
	}
	target := r.origin + "/storage/v1/object/"
	var body []byte
	headers := http.Header{"Apikey": {r.secret}}
	if sign {
		headers.Set("Content-Type", "application/json")
		target += "upload/sign/"
		body = []byte("{}")
	}
	return r.request(ctx, step, method, target+bucket+"/"+key, headers, body)
}

func (r *run) sign(ctx context.Context, name string) (string, time.Time, error) {
	res, err := r.service(ctx, name+" sign", http.MethodPost, name, true)
	if err != nil || res.HTTP != 200 {
		return "", time.Time{}, errors.New("signing did not succeed")
	}
	var data struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(res.body, &data) != nil {
		return "", time.Time{}, errors.New("invalid signing response")
	}
	issued, expiry, err := r.grantTimes(name, data.Token)
	if err != nil || !time.Now().Before(expiry) {
		return "", time.Time{}, errors.New("grant scope or timestamps invalid")
	}
	r.log(event{Step: name + " token window", Issued: &issued, Expires: &expiry})
	return data.Token, expiry, nil
}

func (r *run) grantTimes(name, token string) (time.Time, time.Time, error) {
	key, err := r.key(name)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(token) > maxBody {
		return time.Time{}, time.Time{}, errors.New("invalid grant")
	}
	claims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("invalid grant claims")
	}
	var fields struct {
		Iat    int64  `json:"iat"`
		Exp    int64  `json:"exp"`
		URL    string `json:"url"`
		Scope  string `json:"scope"`
		Upsert *bool  `json:"upsert"`
	}
	if json.Unmarshal(claims, &fields) != nil || fields.Iat <= 0 || fields.Exp <= fields.Iat ||
		fields.URL != bucket+"/"+key || fields.Scope != "upload" || fields.Upsert == nil || *fields.Upsert {
		return time.Time{}, time.Time{}, errors.New("unexpected qualification grant claims")
	}
	return time.Unix(fields.Iat, 0).UTC(), time.Unix(fields.Exp, 0).UTC(), nil
}

func (r *run) resource(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, errors.New("TUS location missing")
	}
	u, err := r.tus.Parse(raw)
	if err != nil || u.Scheme != r.tus.Scheme || u.Host != r.tus.Host || u.User != nil || u.Fragment != "" || u.RawQuery != "" ||
		!strings.HasPrefix(u.Path, r.tus.Path+"/") || len(u.Path) <= len(r.tus.Path)+1 {
		return nil, errors.New("TUS location outside configured endpoint")
	}
	segment := strings.TrimPrefix(u.Path, r.tus.Path+"/")
	if strings.Contains(segment, "/") || segment == "." || segment == ".." {
		return nil, errors.New("TUS location must identify one resource")
	}
	return u, nil
}

func tusHeaders(token string) http.Header {
	return http.Header{"Tus-Resumable": {"1.0.0"}, "X-Signature": {token}, "X-Upsert": {"false"}}
}

func (r *run) create(ctx context.Context, step, name, token string, total int, data []byte, upsert bool) (result, error) {
	key, err := r.key(name)
	if err != nil {
		return result{}, err
	}
	headers := tusHeaders(token)
	if upsert {
		headers.Set("X-Upsert", "true")
	}
	fields := []string{"bucketName " + base64.StdEncoding.EncodeToString([]byte(bucket)),
		"objectName " + base64.StdEncoding.EncodeToString([]byte(key)),
		"contentType " + base64.StdEncoding.EncodeToString([]byte("application/pdf"))}
	headers.Set("Upload-Metadata", strings.Join(fields, ","))
	headers.Set("Upload-Length", strconv.Itoa(total))
	if len(data) > 0 {
		headers.Set("Content-Type", "application/offset+octet-stream")
	}
	return r.request(ctx, step, http.MethodPost, r.tus.String(), headers, data)
}

func (r *run) tusResource(ctx context.Context, step, method, resource, token string, offset int, data []byte) (result, error) {
	u, err := r.resource(resource)
	if err != nil {
		return result{}, err
	}
	headers := tusHeaders(token)
	if method == http.MethodPatch {
		headers.Set("Content-Type", "application/offset+octet-stream")
		headers.Set("Upload-Offset", strconv.Itoa(offset))
	}
	return r.request(ctx, step, method, u.String(), headers, data)
}

func hasOffset(res result, n int) bool { return res.Offset != nil && *res.Offset == int64(n) }
func absent(res result) bool {
	return res.HTTP == 404 || (res.HTTP == 400 && res.ProviderStatus == 404)
}
func clean(r *run, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	deleted, err := r.service(ctx, name+" delete exact key", http.MethodDelete, name, false)
	if err != nil || !(deleted.HTTP >= 200 && deleted.HTTP < 300 || absent(deleted)) {
		return errors.New("exact-key deletion could not be verified")
	}
	gone, err := r.service(ctx, name+" verify absence", http.MethodGet, name, false)
	if err != nil || !absent(gone) {
		return errors.New("exact-key absence could not be verified")
	}
	return nil
}

// Race two already created, distinct resources. Never replace the loser with
// another POST when evaluating competing PATCH finalization.
func (r *run) race(ctx context.Context) (err error) {
	const name = "race.pdf"
	const offset = 16
	defer func() { err = errors.Join(err, clean(r, name)) }()
	token, _, err := r.sign(ctx, name)
	if err != nil {
		return err
	}
	payloads := [2][]byte{syntheticPDF('A'), syntheticPDF('B')}
	var resources [2]string
	for i, data := range payloads {
		r.log(event{Step: fmt.Sprintf("candidate %d", i+1), SHA: checksum(data), Bytes: len(data)})
		res, err := r.create(ctx, fmt.Sprintf("resource %d create incomplete", i+1), name, token, len(data), data[:offset], false)
		if err != nil || res.HTTP != 201 || !hasOffset(res, offset) {
			return errors.New("could not establish two incomplete resources")
		}
		location, err := r.resource(res.header.Get("Location"))
		if err != nil {
			return err
		}
		resources[i] = location.String()
	}
	if resources[0] == resources[1] {
		return errors.New("resources were not distinct")
	}
	for i, resource := range resources {
		head, err := r.tusResource(ctx, fmt.Sprintf("resource %d pre-race HEAD", i+1), http.MethodHead, resource, token, 0, nil)
		if err != nil || (head.HTTP != 200 && head.HTTP != 204) || !hasOffset(head, offset) {
			return errors.New("incomplete offsets could not be verified")
		}
	}
	type outcome struct {
		r   result
		err error
	}
	var outcomes [2]outcome
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, data := range payloads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			outcomes[i].r, outcomes[i].err = r.tusResource(ctx, fmt.Sprintf("resource %d concurrent final PATCH", i+1), http.MethodPatch, resources[i], token, offset, data[offset:])
		}()
	}
	close(start)
	wg.Wait()
	stored, getErr := r.service(ctx, "race stored content", http.MethodGet, name, false)
	if getErr != nil || stored.HTTP != 200 {
		return errors.New("race object could not be read")
	}
	winner := -1
	for i, o := range outcomes {
		if o.err != nil {
			return o.err
		}
		if o.r.HTTP == 204 && hasOffset(o.r, len(payloads[i])) {
			if winner != -1 {
				return errors.New("both competing PATCH requests succeeded")
			}
			winner = i
		} else if o.r.HTTP != 409 && o.r.ProviderStatus != 409 {
			return errors.New("competing PATCH returned an unexpected status")
		}
	}
	if winner < 0 || stored.SHA != checksum(payloads[winner]) {
		return errors.New("stored checksum did not match the single successful finalization")
	}
	replacement := syntheticPDF('X')
	overwrite, err := r.create(ctx, "same grant overwrite POST with x-upsert true", name, token, len(replacement), replacement, true)
	if err != nil {
		return err
	}
	unchanged, err := r.service(ctx, "stored content after overwrite", http.MethodGet, name, false)
	if err != nil || unchanged.HTTP != 200 || unchanged.SHA != stored.SHA || (overwrite.HTTP != 409 && overwrite.ProviderStatus != 409) {
		return errors.New("overwrite rejection or unchanged checksum was not verified")
	}
	return nil
}

func (r *run) startExpiry(ctx context.Context, file *os.File) (expiryState, error) {
	const name = "expiry.pdf"
	payload := syntheticPDF('E')
	token, expiry, err := r.sign(ctx, name)
	if err != nil {
		return expiryState{}, err
	}
	res, err := r.create(ctx, "expiry pre-expiry POST", name, token, len(payload), payload[:16], false)
	if err != nil || res.HTTP != 201 || !hasOffset(res, 16) {
		return expiryState{}, errors.New("expiry POST control did not succeed")
	}
	resource, err := r.resource(res.header.Get("Location"))
	if err != nil {
		return expiryState{}, err
	}
	state := expiryState{Run: r.id, Token: token, Resource: resource.String(), Offset: 16, Expires: expiry}
	control, err := r.tusResource(ctx, "expiry pre-expiry PATCH", http.MethodPatch, state.Resource, token, 16, payload[16:32])
	if err != nil || control.HTTP != 204 || !hasOffset(control, 32) {
		return expiryState{}, errors.New("expiry PATCH control did not advance incomplete resource")
	}
	state.Offset = 32
	if err = json.NewEncoder(file).Encode(state); err != nil {
		return expiryState{}, errors.New("could not save private expiry state")
	}
	if err = file.Sync(); err != nil {
		return expiryState{}, errors.New("could not sync private expiry state")
	}
	return state, nil
}

func (r *run) checkExpiry(ctx context.Context, state expiryState) (err error) {
	if state.Run != r.id || state.Token == "" || state.Offset != 32 || state.Expires.IsZero() {
		return errors.New("invalid expiry state")
	}
	_, expires, claimErr := r.grantTimes("expiry.pdf", state.Token)
	if claimErr != nil || !expires.Equal(state.Expires) {
		return errors.New("expiry state does not match its original grant")
	}
	if _, err = r.resource(state.Resource); err != nil {
		return err
	}
	if time.Now().Before(state.Expires.Add(5 * time.Second)) {
		return errors.New("token expiry check is not due yet")
	}
	defer func() { err = errors.Join(err, clean(r, "expiry.pdf"), clean(r, "race.pdf")) }()
	payload := syntheticPDF('E')
	post, postErr := r.create(ctx, "post-expiry POST", "expiry.pdf", state.Token, len(payload), payload[:16], false)
	patch, patchErr := r.tusResource(ctx, "post-expiry PATCH exact incomplete resource", http.MethodPatch, state.Resource, state.Token, state.Offset, payload[state.Offset:])
	if postErr != nil || patchErr != nil {
		return errors.Join(postErr, patchErr)
	}
	rejected := func(res result) bool {
		return res.HTTP == 401 || res.HTTP == 403 || (res.HTTP == 400 && res.AuthResult != "")
	}
	if !rejected(post) || !rejected(patch) {
		return errors.New("both expiry requests were not conclusively rejected; interpret provider status and retention")
	}
	return nil
}

func execute() error {
	if len(os.Args) != 3 || (os.Args[1] != "start" && os.Args[1] != "check-expiry" && os.Args[1] != "cleanup-race" && os.Args[1] != "wait-expiry") {
		return errors.New("usage: qualify-uploads start|check-expiry|wait-expiry|cleanup-race PRIVATE_STATE_FILE")
	}
	cfg, err := objectstore.ResolveConfigFromEnv(false)
	if err != nil || cfg.StorageURL != projectOrigin || cfg.Bucket != bucket {
		return errors.New("existing XeroxGo project and documents bucket configuration required")
	}
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	store, err := objectstore.NewSupabaseStore(cfg, client)
	if err != nil {
		return errors.New("storage client could not be configured")
	}
	endpoint, err := store.DirectResumableEndpoint()
	if err != nil {
		return errors.New("TUS endpoint could not be configured")
	}
	tus, err := url.Parse(endpoint)
	if err != nil {
		return errors.New("TUS endpoint was invalid")
	}
	r := &run{origin: cfg.StorageURL, secret: cfg.SecretKey, tus: tus, client: client, out: os.Stdout}
	newContext := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 3*time.Minute)
	}
	if os.Args[1] != "start" {
		info, err := os.Lstat(os.Args[2])
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > maxBody {
			return errors.New("private expiry state file must be a regular 0600 file")
		}
		file, err := os.Open(os.Args[2])
		if err != nil {
			return errors.New("private expiry state file could not be opened")
		}
		defer file.Close()
		var state expiryState
		if json.NewDecoder(io.LimitReader(file, maxBody)).Decode(&state) != nil || !validRunID(state.Run) {
			return errors.New("private expiry state file was invalid")
		}
		r.id = state.Run
		if os.Args[1] == "cleanup-race" {
			return clean(r, "race.pdf")
		}
		if os.Args[1] == "wait-expiry" {
			_, expires, err := r.grantTimes("expiry.pdf", state.Token)
			if err != nil || !expires.Equal(state.Expires) {
				return errors.New("expiry state does not match its original grant")
			}
			delay := time.Until(expires.Add(5 * time.Second))
			if delay > 3*time.Hour {
				return errors.New("expiry wait exceeds qualification limit")
			}
			if delay > 0 {
				time.Sleep(delay)
			}
		}
		ctx, cancel := newContext()
		defer cancel()
		return r.checkExpiry(ctx, state)
	}
	var id [12]byte
	if _, err = rand.Read(id[:]); err != nil {
		return errors.New("isolation ID generation failed")
	}
	r.id = hex.EncodeToString(id[:])
	file, err := os.OpenFile(os.Args[2], os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("private expiry state file could not be created")
	}
	defer file.Close()
	ctx, cancel := newContext()
	defer cancel()
	state, expiryErr := r.startExpiry(ctx, file)
	if expiryErr != nil {
		_ = os.Remove(os.Args[2])
		expiryErr = errors.Join(expiryErr, clean(r, "expiry.pdf"))
	}
	raceErr := r.race(ctx)
	if expiryErr == nil {
		h, err := r.tusResource(ctx, "incomplete retention HEAD after race", http.MethodHead, state.Resource, state.Token, 0, nil)
		if err != nil || (h.HTTP != 200 && h.HTTP != 204) || !hasOffset(h, state.Offset) {
			expiryErr = errors.New("short-window retention offset could not be reconfirmed")
		}
		r.log(event{Step: "post-expiry checks pending", Expires: &state.Expires})
	}
	return errors.Join(expiryErr, raceErr)
}

func main() {
	if err := execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Package artifact — S3-compatible backend.
//
// Signs requests with AWS Signature Version 4 using only stdlib:
// crypto/hmac, crypto/sha256, encoding/hex.
//
// Key layout: <Prefix>artifacts/<runID>/<relPath>
// Addressing:  path-style (default for any non-amazonaws.com endpoint)
//
//	virtual-hosted for amazonaws.com
package artifact

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

// DefaultMultipartThreshold is the upload size threshold (in bytes) above
// which multipart upload is used instead of a single PUT. Individual parts
// are also this size (except the final part, which may be smaller).
const DefaultMultipartThreshold = int64(100) << 20 // 100 MiB

// S3Config is the configuration for NewS3Store.
type S3Config struct {
	Endpoint  string // e.g. "https://s3.amazonaws.com" or "http://minio:9000"
	Bucket    string
	Region    string
	Prefix    string // optional, e.g. "litemlflow/"
	AccessKey string
	SecretKey string
	// MultipartThreshold is the minimum upload size that triggers multipart
	// upload. 0 means use DefaultMultipartThreshold.
	MultipartThreshold int64
	// HTTP is optional; a default client is used when nil.
	HTTP *http.Client
}

// S3Store implements the Store interface backed by an S3-compatible object store.
type S3Store struct {
	endpoint           string // base URL, no trailing slash
	bucket             string
	region             string
	prefix             string
	accessKey          string
	secretKey          string
	pathStyle          bool // true → path-style, false → virtual-hosted
	multipartThreshold int64
	http               *http.Client
}

// NewS3Store validates cfg and returns a ready S3Store.
func NewS3Store(cfg S3Config) (*S3Store, error) {
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("s3: endpoint is required")
	}
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("s3: bucket is required")
	}
	// Defense-in-depth bucket name validation (S3 actually rejects invalid
	// names too, but catching it at construction yields a clearer error and
	// blocks accidental host-header injection in virtual-hosted-style URLs).
	if !validBucketName(cfg.Bucket) {
		return nil, fmt.Errorf("s3: bucket name %q must be 3-63 chars, lowercase alphanumeric, hyphen, or dot", cfg.Bucket)
	}
	if cfg.Region == "" {
		return nil, fmt.Errorf("s3: region is required")
	}
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, fmt.Errorf("s3: access_key and secret_key are required")
	}

	// Normalise endpoint: strip trailing slash.
	ep := strings.TrimRight(cfg.Endpoint, "/")

	// Detect addressing style:
	// - amazonaws.com → virtual-hosted (bucket.s3.region.amazonaws.com)
	// - everything else → path-style   (host/bucket/key)
	u, err := url.Parse(ep)
	if err != nil {
		return nil, fmt.Errorf("s3: invalid endpoint %q: %w", ep, err)
	}
	pathStyle := !strings.HasSuffix(u.Hostname(), "amazonaws.com")

	client := cfg.HTTP
	if client == nil {
		// No overall Timeout: it covers the body, so it would cut off any
		// download or part upload longer than the limit. A stalled server is
		// caught by the response-header timeout instead.
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = 60 * time.Second
		client = &http.Client{Transport: tr}
	}

	threshold := cfg.MultipartThreshold
	if threshold <= 0 {
		threshold = DefaultMultipartThreshold
	}

	return &S3Store{
		endpoint:           ep,
		bucket:             cfg.Bucket,
		region:             cfg.Region,
		prefix:             cfg.Prefix,
		accessKey:          cfg.AccessKey,
		secretKey:          cfg.SecretKey,
		pathStyle:          pathStyle,
		multipartThreshold: threshold,
		http:               client,
	}, nil
}

// ---- Store implementation ---------------------------------------------------

// defaultUploadCap is the implicit upload cap when caller passes maxSize<=0.
// It exists so a malicious client streaming an unbounded body cannot exhaust
// server memory. Operators who need to upload >5GiB must explicitly raise
// the per-server cap (config.MaxArtifactSize) AND pass it to Upload().
const defaultUploadCap = int64(5) << 30 // 5 GiB

// Upload stores r at runID/relPath, enforcing maxSize when > 0. When
// maxSize <= 0, defaultUploadCap (5 GiB) is applied as a safety belt.
//
// When the upload is larger than s.multipartThreshold, a multipart upload is
// used (CreateMultipartUpload → UploadPart × N → CompleteMultipartUpload).
// On any error during the part-upload loop, AbortMultipartUpload is called to
// clean up the in-progress upload and prevent orphaned parts from accumulating
// storage costs.
func (s *S3Store) Upload(runID, relPath string, r io.Reader, maxSize int64) error {
	if err := validateRunID(runID); err != nil {
		return err
	}
	if cleanRelPath(relPath) == "" {
		// An upload must name an object inside the run, not the run root.
		return ErrInvalidPath
	}
	key := s.key(runID, relPath)

	if maxSize <= 0 {
		maxSize = defaultUploadCap
	}

	// Read up to one part into memory to (a) enforce the size cap and (b)
	// know Content-Length for SigV4. Anything larger is spooled to a temp
	// file and sent as a multipart upload, so memory stays bounded by the
	// part size rather than by maxSize (previously the whole object — up to
	// 5 GiB — was buffered in RAM per request).
	firstCap := s.multipartThreshold
	if maxSize < firstCap {
		firstCap = maxSize
	}
	buf := &bytes.Buffer{}
	n, err := io.Copy(buf, io.LimitReader(r, firstCap+1))
	if err != nil {
		return fmt.Errorf("s3 upload read: %w", err)
	}
	if n > maxSize {
		return ErrPayloadTooBig
	}
	if n > s.multipartThreshold {
		return s.uploadSpooled(key, buf, r, maxSize)
	}
	data := buf.Bytes()

	body := bytes.NewReader(data)
	req, err := s.newRequest(http.MethodPut, key, body, n, nil)
	if err != nil {
		return fmt.Errorf("s3 upload: %w", err)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return fmt.Errorf("s3 upload: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("s3 upload: status %d: %s", resp.StatusCode, msg)
	}
	return nil
}

// ---- multipart upload helpers -----------------------------------------------

// multipartPart records the part number and ETag for CompleteMultipartUpload.
type multipartPart struct {
	Number int
	ETag   string
}

// uploadSpooled writes head followed by the rest of r (capped at maxSize in
// total) to a temp file, then uploads it with the multipart API.
func (s *S3Store) uploadSpooled(key string, head *bytes.Buffer, r io.Reader, maxSize int64) error {
	tmp, err := os.CreateTemp("", "lmf-s3-upload-*")
	if err != nil {
		return fmt.Errorf("s3 upload spool: %w", err)
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()
	headLen := int64(head.Len())
	if _, err := head.WriteTo(tmp); err != nil {
		return fmt.Errorf("s3 upload spool: %w", err)
	}
	rest, err := io.Copy(tmp, io.LimitReader(r, maxSize-headLen+1))
	if err != nil {
		return fmt.Errorf("s3 upload read: %w", err)
	}
	size := headLen + rest
	if size > maxSize {
		return ErrPayloadTooBig
	}
	return s.uploadMultipart(key, tmp, size)
}

// uploadMultipart sends body using the S3 multipart upload API:
//
//  1. POST /{bucket}/{key}?uploads           → UploadId
//  2. PUT  /{bucket}/{key}?partNumber=N&uploadId=<id>  (for each chunk)
//  3. POST /{bucket}/{key}?uploadId=<id>    (complete)
//
// On any error after step 1, AbortMultipartUpload is called so that S3 does
// not retain orphaned parts.
func (s *S3Store) uploadMultipart(key string, body io.ReaderAt, size int64) error {
	uploadID, err := s.initiateMultipart(key)
	if err != nil {
		return fmt.Errorf("s3 multipart initiate: %w", err)
	}

	// Split body into chunks of multipartThreshold bytes each, reusing one
	// part-sized buffer.
	var parts []multipartPart
	partNum := 1
	var offset int64
	chunkBuf := make([]byte, s.multipartThreshold)
	for offset < size {
		end := offset + s.multipartThreshold
		if end > size {
			end = size
		}
		chunk := chunkBuf[:end-offset]
		if _, err := body.ReadAt(chunk, offset); err != nil && !errors.Is(err, io.EOF) {
			_ = s.abortMultipart(key, uploadID)
			return fmt.Errorf("s3 multipart read part %d: %w", partNum, err)
		}
		etag, uploadErr := s.uploadPart(key, uploadID, partNum, chunk)
		if uploadErr != nil {
			// Guarantee cleanup of the in-progress multipart upload so orphaned
			// parts are not retained by S3/MinIO (which would incur storage cost
			// and leak information about the failed upload).
			_ = s.abortMultipart(key, uploadID)
			return fmt.Errorf("s3 multipart part %d: %w", partNum, uploadErr)
		}
		parts = append(parts, multipartPart{Number: partNum, ETag: etag})
		partNum++
		offset = end
	}

	if err := s.completeMultipart(key, uploadID, parts); err != nil {
		_ = s.abortMultipart(key, uploadID)
		return fmt.Errorf("s3 multipart complete: %w", err)
	}
	return nil
}

// initiateMultipart sends POST /{bucket}/{key}?uploads and returns the UploadId.
func (s *S3Store) initiateMultipart(key string) (string, error) {
	params := url.Values{}
	params.Set("uploads", "")

	req, err := s.newRequest(http.MethodPost, key, nil, 0, params)
	if err != nil {
		return "", err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d: %s", resp.StatusCode, respBody)
	}

	// Parse the XML response: <InitiateMultipartUploadResult><UploadId>…</UploadId>
	var result struct {
		XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
		UploadID string   `xml:"UploadId"`
	}
	if err := xml.Unmarshal(respBody, &result); err != nil {
		return "", fmt.Errorf("parse initiate response: %w", err)
	}
	if result.UploadID == "" {
		return "", fmt.Errorf("empty UploadId in initiate response")
	}
	return result.UploadID, nil
}

// uploadPart sends one part of a multipart upload and returns the ETag.
func (s *S3Store) uploadPart(key, uploadID string, partNum int, body []byte) (string, error) {
	params := url.Values{}
	params.Set("partNumber", fmt.Sprintf("%d", partNum))
	params.Set("uploadId", uploadID)

	bodyReader := bytes.NewReader(body)
	req, err := s.newRequest(http.MethodPut, key, bodyReader, int64(len(body)), params)
	if err != nil {
		return "", err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("status %d: %s", resp.StatusCode, msg)
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		etag = resp.Header.Get("Etag")
	}
	return etag, nil
}

// completeMultipart sends the CompleteMultipartUpload XML request.
func (s *S3Store) completeMultipart(key, uploadID string, parts []multipartPart) error {
	params := url.Values{}
	params.Set("uploadId", uploadID)

	// Build the XML body.
	type xmlPart struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}
	type xmlComplete struct {
		XMLName xml.Name  `xml:"CompleteMultipartUpload"`
		Parts   []xmlPart `xml:"Part"`
	}
	xmlParts := make([]xmlPart, len(parts))
	for i, p := range parts {
		xmlParts[i] = xmlPart{PartNumber: p.Number, ETag: p.ETag}
	}
	xmlBody, err := xml.Marshal(xmlComplete{Parts: xmlParts})
	if err != nil {
		return fmt.Errorf("marshal complete XML: %w", err)
	}

	bodyReader := bytes.NewReader(xmlBody)
	req, err := s.newRequest(http.MethodPost, key, bodyReader, int64(len(xmlBody)), params)
	if err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d: %s", resp.StatusCode, respBody)
	}
	// S3 sends the 200 header before assembling the object, so a failure can
	// only be reported as an <Error> document in the body.
	var failure struct {
		XMLName xml.Name `xml:"Error"`
		Code    string   `xml:"Code"`
		Message string   `xml:"Message"`
	}
	if xml.Unmarshal(respBody, &failure) == nil {
		return fmt.Errorf("%s: %s", failure.Code, failure.Message)
	}
	return nil
}

// abortMultipart sends DELETE /{bucket}/{key}?uploadId=<id> to cancel an
// in-progress multipart upload and free any already-uploaded parts on the
// server side.
func (s *S3Store) abortMultipart(key, uploadID string) error {
	params := url.Values{}
	params.Set("uploadId", uploadID)

	req, err := s.newRequest(http.MethodDelete, key, nil, 0, params)
	if err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("abort multipart: status %d: %s", resp.StatusCode, msg)
	}
	return nil
}

// Open returns an io.ReadCloser for the object and its size.
func (s *S3Store) Open(runID, relPath string) (io.ReadCloser, int64, error) {
	if err := validateRunID(runID); err != nil {
		return nil, 0, err
	}
	key := s.key(runID, relPath)

	req, err := s.newRequest(http.MethodGet, key, nil, 0, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("s3 open: %w", err)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("s3 open: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, 0, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, 0, fmt.Errorf("s3 open: status %d: %s", resp.StatusCode, msg)
	}
	return resp.Body, resp.ContentLength, nil
}

// Delete removes a single object or all objects under a key prefix (directory).
//
// Existence is determined by listing, not by the DELETE status: real S3 (and
// MinIO) answer DeleteObject with 204 whether or not the key exists, so the
// previous "DELETE first, fall back to prefix on 404" logic never deleted a
// directory's contents on a real backend and never reported ErrNotFound.
func (s *S3Store) Delete(runID, relPath string) error {
	if err := validateRunID(runID); err != nil {
		return err
	}
	key := strings.TrimSuffix(s.key(runID, relPath), "/")
	dirPrefix := key + "/"

	keys, err := s.listAllKeys(key)
	if err != nil {
		return err
	}
	var targets []string
	for _, k := range keys {
		// The listing prefix also matches siblings sharing the name prefix
		// (e.g. "a.txt" vs "a.txt.bak"); keep only the object itself and
		// objects below it.
		if k == key || strings.HasPrefix(k, dirPrefix) {
			targets = append(targets, k)
		}
	}
	if len(targets) == 0 {
		return ErrNotFound
	}
	for _, k := range targets {
		if delErr := s.deleteObject(k); delErr != nil && !isNotFound(delErr) {
			return delErr
		}
	}
	return nil
}

// List returns immediate children of runID/dir using ListObjectsV2 with a
// delimiter so subdirectories collapse into "common prefixes".
func (s *S3Store) List(runID, dir string) ([]ListEntry, error) {
	if err := validateRunID(runID); err != nil {
		return nil, err
	}

	// The prefix to list under: everything inside the run's artifact subtree.
	// If dir is empty we list the top level; otherwise append dir with trailing /.
	baseKey := s.key(runID, "")
	listPrefix := baseKey
	if d := cleanRelPath(dir); d != "" {
		listPrefix = baseKey + d + "/"
	}

	type xmlContents struct {
		Key  string `xml:"Key"`
		Size int64  `xml:"Size"`
	}
	type xmlPrefix struct {
		Prefix string `xml:"Prefix"`
	}
	type xmlListResp struct {
		XMLName        xml.Name      `xml:"ListBucketResult"`
		Contents       []xmlContents `xml:"Contents"`
		CommonPrefixes []xmlPrefix   `xml:"CommonPrefixes"`
		IsTruncated    bool          `xml:"IsTruncated"`
		NextToken      string        `xml:"NextContinuationToken"`
	}

	var entries []ListEntry
	var contToken string

	for {
		params := url.Values{}
		params.Set("list-type", "2")
		params.Set("prefix", listPrefix)
		params.Set("delimiter", "/")
		if contToken != "" {
			params.Set("continuation-token", contToken)
		}

		req, err := s.newRequest(http.MethodGet, "", nil, 0, params)
		if err != nil {
			return nil, fmt.Errorf("s3 list: %w", err)
		}
		resp, err := s.http.Do(req)
		if err != nil {
			return nil, fmt.Errorf("s3 list: %w", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("s3 list: status %d: %s", resp.StatusCode, body)
		}

		var result xmlListResp
		if err := xml.Unmarshal(body, &result); err != nil {
			return nil, fmt.Errorf("s3 list: parse response: %w", err)
		}

		// Each common prefix is a sub-directory.
		for _, cp := range result.CommonPrefixes {
			// Strip the base prefix and trailing slash to get the relative path.
			rel := strings.TrimPrefix(cp.Prefix, baseKey)
			rel = strings.TrimSuffix(rel, "/")
			entries = append(entries, ListEntry{Path: rel, IsDir: true})
		}
		// Each content is a file.
		for _, c := range result.Contents {
			rel := strings.TrimPrefix(c.Key, baseKey)
			if rel == "" {
				// Skip the "directory object" placeholder if any.
				continue
			}
			entries = append(entries, ListEntry{Path: rel, IsDir: false, Size: c.Size})
		}

		if !result.IsTruncated {
			break
		}
		contToken = result.NextToken
	}

	return entries, nil
}

// ---- internal helpers -------------------------------------------------------

// key builds the full S3 object key for a run + relative path.
// Layout: <Prefix>artifacts/<runID>/<relPath>
func (s *S3Store) key(runID, relPath string) string {
	return s.prefix + "artifacts/" + runID + "/" + cleanRelPath(relPath)
}

// cleanRelPath normalises an artifact-relative path the same way
// FilesystemStore does (Clean of "/"+rel): "." and ".." segments are
// resolved and can never climb above the run root, duplicate slashes
// collapse, and the result has no leading/trailing slash ("" = run root).
// Previously relPath was used verbatim, so "../<other-run>/x" produced a key
// containing "/../" — which path-normalising S3 gateways and proxies resolve
// into another run's (or another prefix's) objects.
func cleanRelPath(relPath string) string {
	return strings.TrimPrefix(path.Clean("/"+relPath), "/")
}

// objectURL builds the full HTTP URL for a specific key. Each path segment
// of the key is percent-encoded so keys with spaces, parentheses, etc. don't
// break either url.Parse or SigV4 canonicalization.
//
// When key is empty it targets the bucket root (for listing).
func (s *S3Store) objectURL(key string) string {
	encoded := encodeKeyPath(key)
	if s.pathStyle {
		if encoded == "" {
			return s.endpoint + "/" + s.bucket
		}
		return s.endpoint + "/" + s.bucket + "/" + encoded
	}
	// Virtual-hosted style: inject bucket into host.
	u, _ := url.Parse(s.endpoint)
	u.Host = s.bucket + "." + u.Host
	if encoded == "" {
		return u.String()
	}
	return u.String() + "/" + encoded
}

// awsEscape percent-encodes everything except the RFC 3986 unreserved
// characters, which is the encoding SigV4 signs. url.PathEscape leaves
// "=", "+", "@", ":", "&" and "$" as they are and url.QueryEscape turns a space
// into "+", so keys like "epoch=1.ckpt" failed with SignatureDoesNotMatch.
func awsEscape(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&15])
	}
	return b.String()
}

// encodeKeyPath percent-encodes each segment of the key while preserving
// segment separators ("/").
func encodeKeyPath(key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = awsEscape(p)
	}
	return strings.Join(parts, "/")
}

// newRequest creates a signed HTTP request.
// key="" targets the bucket (for ListObjectsV2).
// body may be nil (for GET/DELETE). contentLength=-1 means unknown (streaming).
func (s *S3Store) newRequest(method, key string, body io.Reader, contentLength int64, params url.Values) (*http.Request, error) {
	rawURL := s.objectURL(key)
	if len(params) > 0 {
		rawURL += "?" + canonicalQuery(params)
	}

	req, err := http.NewRequest(method, rawURL, body)
	if err != nil {
		return nil, err
	}
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}

	now := time.Now().UTC()
	if err := s.sign(req, now, body, contentLength); err != nil {
		return nil, fmt.Errorf("sign: %w", err)
	}
	return req, nil
}

// sign adds the AWS SigV4 Authorization header (and x-amz-date / x-amz-content-sha256).
//
// For bodies that are io.Reader we compute the hash from the buffered bytes when
// available (bytes.Buffer / bytes.Reader). For streaming uploads with unknown
// content we use the "UNSIGNED-PAYLOAD" shortcut which is accepted by S3 and
// MinIO when using HTTP (not HTTPS mandatory auth).
//
// SigV4 reference: https://docs.aws.amazon.com/general/latest/gr/sigv4_signing.html
func (s *S3Store) sign(req *http.Request, t time.Time, body io.Reader, contentLength int64) error {
	dateStamp := t.Format("20060102")
	amzDate := t.Format("20060102T150405Z")

	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("Host", req.URL.Host)

	// Payload hash.
	payloadHash := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" // SHA256("")
	if body != nil {
		switch v := body.(type) {
		case *bytes.Buffer:
			payloadHash = sha256hex(v.Bytes())
		case *bytes.Reader:
			data := make([]byte, v.Len())
			_, _ = v.Read(data)
			_, _ = v.Seek(0, io.SeekStart)
			payloadHash = sha256hex(data)
		default:
			// Streaming body — use unsigned payload sentinel.
			payloadHash = "UNSIGNED-PAYLOAD"
		}
	}
	req.Header.Set("x-amz-content-sha256", payloadHash)

	// Content-Type for PUTs.
	if req.Method == http.MethodPut && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/octet-stream")
	}

	// ---- Step 1: Canonical request ------------------------------------------

	// The URL is already built in canonical form (encodeKeyPath and
	// canonicalQuery), so what is signed is exactly what is sent.
	canonicalURI := encodeKeyPath(req.URL.Path)
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQS := req.URL.RawQuery

	// Canonical headers: lowercase name, trimmed value, sorted.
	signedHeaderNames, canonicalHeaders := buildCanonicalHeaders(req)

	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQS,
		canonicalHeaders,
		signedHeaderNames,
		payloadHash,
	}, "\n")

	// ---- Step 2: String to sign ---------------------------------------------

	scope := strings.Join([]string{dateStamp, s.region, "s3", "aws4_request"}, "/")
	credentialScope := dateStamp + "/" + s.region + "/s3/aws4_request"
	strToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256hex([]byte(canonicalReq)),
	}, "\n")

	// ---- Step 3: Signing key ------------------------------------------------

	signingKey := deriveSigningKey(s.secretKey, dateStamp, s.region, "s3")

	// ---- Step 4: Signature --------------------------------------------------

	signature := hex.EncodeToString(hmacSHA256(signingKey, []byte(strToSign)))

	// ---- Step 5: Authorization header ---------------------------------------

	auth := fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s.accessKey, scope, signedHeaderNames, signature,
	)
	req.Header.Set("Authorization", auth)

	return nil
}

// deleteObject sends a DELETE request for a single key.
func (s *S3Store) deleteObject(key string) error {
	req, err := s.newRequest(http.MethodDelete, key, nil, 0, nil)
	if err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("s3 delete: status %d: %s", resp.StatusCode, msg)
	}
	return nil
}

// listAllKeys returns all object keys whose names start with prefix
// (paginating through ListObjectsV2 results).
func (s *S3Store) listAllKeys(prefix string) ([]string, error) {
	type xmlContents struct {
		Key string `xml:"Key"`
	}
	type xmlResp struct {
		XMLName     xml.Name      `xml:"ListBucketResult"`
		Contents    []xmlContents `xml:"Contents"`
		IsTruncated bool          `xml:"IsTruncated"`
		NextToken   string        `xml:"NextContinuationToken"`
	}

	var keys []string
	var contToken string

	for {
		params := url.Values{}
		params.Set("list-type", "2")
		params.Set("prefix", prefix)
		if contToken != "" {
			params.Set("continuation-token", contToken)
		}

		req, err := s.newRequest(http.MethodGet, "", nil, 0, params)
		if err != nil {
			return nil, err
		}
		resp, err := s.http.Do(req)
		if err != nil {
			return nil, err
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("s3 list all keys: status %d: %s", resp.StatusCode, body)
		}

		var result xmlResp
		if err := xml.Unmarshal(body, &result); err != nil {
			return nil, fmt.Errorf("s3 list all keys: parse: %w", err)
		}
		for _, c := range result.Contents {
			keys = append(keys, c.Key)
		}
		if !result.IsTruncated {
			break
		}
		contToken = result.NextToken
	}
	return keys, nil
}

// isNotFound reports whether err is an ErrNotFound sentinel.
func isNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}

// ---- SigV4 primitives -------------------------------------------------------

func sha256hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

// deriveSigningKey builds the SigV4 signing key:
//
//	kDate     = HMAC("AWS4" + secret, date)
//	kRegion   = HMAC(kDate, region)
//	kService  = HMAC(kRegion, service)
//	kSigning  = HMAC(kService, "aws4_request")
func deriveSigningKey(secret, date, region, service string) []byte {
	kSecret := []byte("AWS4" + secret)
	kDate := hmacSHA256(kSecret, []byte(date))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	return hmacSHA256(kService, []byte("aws4_request"))
}

// canonicalQuery returns the query string exactly as SigV4 requires: keys
// sorted, then values sorted for each key, strictly percent-encoded.
func canonicalQuery(vals url.Values) string {
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), vals[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, awsEscape(k)+"="+awsEscape(v))
		}
	}
	return strings.Join(parts, "&")
}

// buildCanonicalHeaders returns (signedHeaderNames, canonicalHeadersBlock).
// Headers are lowercased, sorted, and trimmed.
func buildCanonicalHeaders(req *http.Request) (signedHeaderNames, canonicalHeaders string) {
	// Collect the headers we will sign.
	// Always sign: host, content-type (when present), and all x-amz-* headers.
	type kv struct{ k, v string }
	var pairs []kv

	// Host is taken from req.URL.Host (not from the Header map).
	pairs = append(pairs, kv{"host", req.URL.Host})

	for name, vals := range req.Header {
		lower := strings.ToLower(name)
		if lower == "host" {
			continue // already added
		}
		if lower == "content-type" || strings.HasPrefix(lower, "x-amz-") {
			val := strings.TrimSpace(strings.Join(vals, ","))
			pairs = append(pairs, kv{lower, val})
		}
	}

	// Sort by key.
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].k < pairs[j].k })

	var headerLines []string
	var names []string
	for _, p := range pairs {
		headerLines = append(headerLines, p.k+":"+p.v)
		names = append(names, p.k)
	}

	signedHeaderNames = strings.Join(names, ";")
	canonicalHeaders = strings.Join(headerLines, "\n") + "\n"
	return
}

// validateRunID mirrors FilesystemStore.absoluteFor's runID checks.
func validateRunID(runID string) error {
	if runID == "" {
		return ErrInvalidPath
	}
	if strings.ContainsAny(runID, "/\\") {
		return ErrInvalidPath
	}
	// Block obvious traversal attempts.
	if strings.Contains(runID, "..") {
		return ErrInvalidPath
	}
	return nil
}

// validBucketName checks the AWS S3 bucket-naming rules: 3-63 chars,
// lowercase alphanumeric, hyphens, dots; cannot start/end with hyphen or
// dot; cannot be formatted as an IP address; cannot have adjacent dots.
// Real S3 also rejects more cases; this is defense in depth, not validation.
func validBucketName(name string) bool {
	if len(name) < 3 || len(name) > 63 {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '.':
			if i == 0 || i == len(name)-1 {
				return false
			}
		default:
			return false
		}
	}
	return !strings.Contains(name, "..")
}

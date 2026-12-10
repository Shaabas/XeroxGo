package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"xeroxgo/cloud-backend/internal/store"
)

func createTestOrderWithArtifacts(ctx context.Context, st *store.Store, order store.Order) error {
	jobIDs := make([]string, 0, max(1, len(order.Documents)))
	shas := make([]string, 0, max(1, len(order.Documents)))
	if len(order.Documents) == 0 {
		jobIDs = append(jobIDs, order.Command.JobID)
		shas = append(shas, order.Command.SHA256Checksum)
	} else {
		for _, doc := range order.Documents {
			jobIDs = append(jobIDs, doc.JobID)
			shas = append(shas, doc.SHA256Checksum)
		}
	}

	opID := "test_seed_" + order.OrderID
	keysByJob := make(map[string]string, len(jobIDs))
	for i, jid := range jobIDs {
		key := fmt.Sprintf("orders/%s/%s.pdf", order.OrderID, jid)
		sha := strings.TrimSpace(shas[i])
		if sha == "" {
			sha = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		}
		if err := st.StageArtifact(ctx, store.DocumentArtifact{
			ObjectKey:      key,
			Kind:           store.ArtifactKindOrderJobPDF,
			OwnerID:        order.OrderID,
			SizeBytes:      128,
			SHA256Checksum: sha,
			OperationID:    opID,
		}); err != nil {
			return err
		}
		keysByJob[jid] = key
	}

	return st.CreateOrderWithArtifacts(ctx, order, -1, opID, keysByJob)
}

func buildValidSizedPDF(t *testing.T, targetSize int) []byte {
	t.Helper()
	var head bytes.Buffer
	head.WriteString("%PDF-1.4\n")
	offsets := make([]int, 5) // objects 1..4

	offsets[1] = head.Len()
	head.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")

	offsets[2] = head.Len()
	head.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")

	offsets[3] = head.Len()
	head.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R >>\nendobj\n")

	content := "BT /F1 12 Tf 72 720 Td (Valid 50MB PDF) Tj ET\n"
	offsets[4] = head.Len()
	fmt.Fprintf(&head, "4 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(content), content)

	var tail bytes.Buffer
	tail.WriteString("xref\n0 5\n0000000000 65535 f \n")
	for i := 1; i <= 4; i++ {
		fmt.Fprintf(&tail, "%010d 00000 n \n", offsets[i])
	}
	tail.WriteString("trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n")
	tailSuffix := "\n%%EOF\n"

	padLen := targetSize - head.Len() - 3 - tail.Len() - 8 - len(tailSuffix)
	if padLen < 0 {
		t.Fatalf("targetSize %d too small", targetSize)
	}
	for iter := 0; iter < 5; iter++ {
		xrefOffset := head.Len() + 3 + padLen
		xrefStr := fmt.Sprintf("%d", xrefOffset)
		totalLen := xrefOffset + tail.Len() + len(xrefStr) + len(tailSuffix)
		if totalLen == targetSize {
			var out bytes.Buffer
			out.Grow(targetSize)
			out.Write(head.Bytes())
			out.WriteString("% ")
			out.Write(bytes.Repeat([]byte("P"), padLen))
			out.WriteByte('\n')
			out.Write(tail.Bytes())
			out.WriteString(xrefStr)
			out.WriteString(tailSuffix)
			if out.Len() != targetSize {
				t.Fatalf("internal size mismatch: got %d, want %d", out.Len(), targetSize)
			}
			return out.Bytes()
		}
		padLen += targetSize - totalLen
	}
	t.Fatalf("failed to converge on targetSize %d", targetSize)
	return nil
}

func createTestPDFWithPages(t *testing.T, dir string, n int) string {
	t.Helper()
	pdfPath := filepath.Join(dir, "fixture_"+strconv.Itoa(n)+"p.pdf")
	var ps strings.Builder
	for i := 1; i <= n; i++ {
		ps.WriteString("/Helvetica findfont 24 scalefont setfont 100 700 moveto (Page ")
		ps.WriteString(strconv.Itoa(i))
		ps.WriteString(") show showpage ")
	}

	cmd := exec.Command("gs",
		"-sDEVICE=pdfwrite",
		"-sPAPERSIZE=a4",
		"-dFIXEDMEDIA",
		"-dNOPAUSE",
		"-dBATCH",
		"-dQUIET",
		"-sOutputFile="+pdfPath,
		"-c",
		ps.String(),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("failed to generate %d-page test PDF: %s: %v", n, strings.TrimSpace(string(out)), err)
	}
	return pdfPath
}

func submitDraftOrderForTest(t *testing.T, app *appServer, h http.Handler, kioskID string, files [][]byte, filenames []string, options []docItemMeta) map[string]interface{} {
	t.Helper()
	if len(files) != len(filenames) || len(files) != len(options) {
		t.Fatalf("files (%d), filenames (%d), and options (%d) must have equal length", len(files), len(filenames), len(options))
	}
	const origin = "https://xeroxgo.example"
	ctx := context.Background()

	root := doDraftReq(t, h, http.MethodPost, "/api/drafts", nil, nil, origin)
	if root.Code != http.StatusCreated && root.Code != http.StatusOK {
		t.Fatalf("create draft failed: %d %s", root.Code, root.Body.String())
	}
	cookies := root.Result().Cookies()

	type submitDoc struct {
		DocumentID string      `json:"document_id"`
		Options    docItemMeta `json:"options"`
	}
	submitDocs := make([]submitDoc, 0, len(files))
	for i := range files {
		docID, _ := addTestDirectDocument(t, h, cookies, filenames[i], files[i])
		app.processNextDraftVerification(ctx)
		submitDocs = append(submitDocs, submitDoc{DocumentID: docID, Options: options[i]})
	}

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	idemKey := "idem-" + hex.EncodeToString(rnd[:])
	subPayload, _ := json.Marshal(map[string]interface{}{
		"kiosk_id":  kioskID,
		"documents": submitDocs,
	})
	req := httptest.NewRequest(http.MethodPost, origin+"/api/drafts/submissions", bytes.NewReader(subPayload))
	req.Header.Set("Origin", origin)
	req.Header.Set("Idempotency-Key", idemKey)
	for _, ck := range cookies {
		req.AddCookie(ck)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted && rr.Code != http.StatusOK {
		t.Fatalf("submit draft failed: %d %s", rr.Code, rr.Body.String())
	}
	loc := rr.Header().Get("Location")
	if loc == "" {
		t.Fatalf("missing Location header in submit response")
	}

	app.processOneDraftSubmission(ctx)

	rrPoll := doDraftReq(t, h, http.MethodGet, loc, nil, cookies, origin)
	if rrPoll.Code != http.StatusOK {
		t.Fatalf("poll submission %s failed: %d %s", loc, rrPoll.Code, rrPoll.Body.String())
	}
	var subStatus map[string]interface{}
	if err := json.Unmarshal(rrPoll.Body.Bytes(), &subStatus); err != nil {
		t.Fatalf("decode submission status: %v", err)
	}
	if stStr, _ := subStatus["state"].(string); stStr != "ACCEPTED" {
		t.Fatalf("expected ACCEPTED submission, got %+v", subStatus)
	}
	return subStatus
}

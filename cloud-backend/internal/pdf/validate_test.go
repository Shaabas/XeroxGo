package pdf

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func writeSimplePDF(t *testing.T, path string) {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	var offsets []int
	addObj := func(body string) {
		offsets = append(offsets, buf.Len())
		buf.WriteString(fmt.Sprintf("%d 0 obj\n%s\nendobj\n", len(offsets), body))
	}
	addObj("<< /Type /Catalog /Pages 2 0 R >>")
	addObj("<< /Type /Pages /Kids [4 0 R] /Count 1 >>")
	addObj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	addObj("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 3 0 R >> >> >>")
	xrefOffset := buf.Len()
	buf.WriteString(fmt.Sprintf("xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1))
	for _, off := range offsets {
		buf.WriteString(fmt.Sprintf("%010d 00000 n \n", off))
	}
	buf.WriteString(fmt.Sprintf("trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xrefOffset))
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}
}

func TestValidateUnencryptedPDF(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	valid := filepath.Join(tmpDir, "valid.pdf")
	writeSimplePDF(t, valid)
	if err := ValidateUnencryptedPDF(ctx, valid); err != nil {
		t.Fatalf("ValidateUnencryptedPDF(valid) failed: %v", err)
	}

	corrupt := filepath.Join(tmpDir, "corrupt.pdf")
	if err := os.WriteFile(corrupt, []byte("not a pdf"), 0600); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}
	if err := ValidateUnencryptedPDF(ctx, corrupt); err == nil {
		t.Fatal("expected error for corrupt PDF, got nil")
	}

	encrypted := filepath.Join(tmpDir, "encrypted.pdf")
	cmd := exec.Command("qpdf", "--encrypt", "userpw", "ownerpw", "256", "--", valid, encrypted)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("qpdf --encrypt failed: %v (%s)", err, string(out))
	}
	if err := ValidateUnencryptedPDF(ctx, encrypted); err == nil {
		t.Fatal("expected error for encrypted PDF, got nil")
	}
}

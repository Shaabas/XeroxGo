package spooler

import (
	"bytes"
	"fmt"
	"strings"
)

func buildValidTestPDFBytes(pages int) []byte {
	if pages < 1 {
		pages = 1
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, 0, 3+pages*2)
	addObj := func(body string) {
		offsets = append(offsets, buf.Len())
		buf.WriteString(fmt.Sprintf("%d 0 obj\n%s\nendobj\n", len(offsets), body))
	}
	addObj("<< /Type /Catalog /Pages 2 0 R >>")
	kids := make([]string, 0, pages)
	for i := 0; i < pages; i++ {
		kids = append(kids, fmt.Sprintf("%d 0 R", 4+i*2))
	}
	addObj(fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), pages))
	addObj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	for i := 0; i < pages; i++ {
		contentObjNum := 4 + i*2 + 1
		addObj(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", contentObjNum))
		stream := fmt.Sprintf("BT /F1 24 Tf 72 720 Td (Page %d) Tj ET\n", i+1)
		addObj(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream))
	}
	xrefOffset := buf.Len()
	buf.WriteString(fmt.Sprintf("xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1))
	for _, off := range offsets {
		buf.WriteString(fmt.Sprintf("%010d 00000 n \n", off))
	}
	buf.WriteString(fmt.Sprintf("trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xrefOffset))
	return buf.Bytes()
}

func canonicalTestDownloadURL(kioskID, orderID, jobID string) string {
	return fmt.Sprintf("/api/k/%s/orders/%s/jobs/%s/pdf", kioskID, orderID, jobID)
}

func wsURLFromHTTP(httpURL string) string {
	if strings.HasPrefix(httpURL, "https://") {
		return "wss://" + strings.TrimPrefix(httpURL, "https://") + "/ws"
	}
	return "ws://" + strings.TrimPrefix(httpURL, "http://") + "/ws"
}

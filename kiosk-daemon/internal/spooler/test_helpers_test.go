package spooler

import (
	"fmt"
	"strings"
)

func canonicalTestDownloadURL(kioskID, orderID, jobID string) string {
	return fmt.Sprintf("/api/k/%s/orders/%s/jobs/%s/pdf", kioskID, orderID, jobID)
}

func wsURLFromHTTP(httpURL string) string {
	if strings.HasPrefix(httpURL, "https://") {
		return "wss://" + strings.TrimPrefix(httpURL, "https://") + "/ws"
	}
	return "ws://" + strings.TrimPrefix(httpURL, "http://") + "/ws"
}

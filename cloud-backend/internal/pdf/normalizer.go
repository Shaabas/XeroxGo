package pdf

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// ValidateUnencryptedPDF checks the PDF structure and rejects encrypted input.
func ValidateUnencryptedPDF(ctx context.Context, inputPath string) error {
	cmdCheck := exec.CommandContext(ctx, "qpdf", "--check", inputPath)
	outCheck, errCheck := cmdCheck.CombinedOutput()
	if errCheck != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(errCheck, &exitErr) {
			if exitErr.ExitCode() != 3 {
				return fmt.Errorf("qpdf --check failed (exit code %d): %s: %w", exitErr.ExitCode(), strings.TrimSpace(string(outCheck)), errCheck)
			}
			// Exit status 3 is warning-only; accepted per specification
		} else {
			return fmt.Errorf("failed to execute qpdf --check: %s: %w", strings.TrimSpace(string(outCheck)), errCheck)
		}
	}

	cmdEnc := exec.CommandContext(ctx, "qpdf", "--is-encrypted", inputPath)
	outEnc, errEnc := cmdEnc.CombinedOutput()
	if errEnc == nil {
		// Exit code 0 means the PDF is encrypted
		return fmt.Errorf("pdf is encrypted: %s", inputPath)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exitErrEnc *exec.ExitError
	if errors.As(errEnc, &exitErrEnc) {
		if exitErrEnc.ExitCode() != 2 {
			// Exit code 2 means not encrypted; any other code is an error
			return fmt.Errorf("qpdf --is-encrypted failed (exit code %d): %s: %w", exitErrEnc.ExitCode(), strings.TrimSpace(string(outEnc)), errEnc)
		}
	} else {
		return fmt.Errorf("failed to execute qpdf --is-encrypted: %s: %w", strings.TrimSpace(string(outEnc)), errEnc)
	}

	return nil
}

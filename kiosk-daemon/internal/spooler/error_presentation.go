package spooler

import (
	"strings"
	"time"

	"xeroxgo/kiosk-daemon/internal/ui_ipc"
	"xeroxgo/pkg/contracts"
)

const defaultErrorInstruction = "Please try again later."

// errorPresentation holds structured customer-facing copy for ModeError.
type errorPresentation struct {
	Title       string
	Description string
	Instruction string
}

func (p errorPresentation) screenState() ui_ipc.ScreenState {
	return ui_ipc.ScreenState{
		Mode:             ui_ipc.ModeError,
		Message:          p.Title,
		Detail:           p.Description,
		ErrorTitle:       p.Title,
		ErrorDescription: p.Description,
		ErrorInstruction: p.Instruction,
	}
}

var (
	errPresPaperJam = errorPresentation{
		Title:       "Paper Jam",
		Description: "A paper jam has been detected inside the printer.",
		Instruction: defaultErrorInstruction,
	}
	errPresOutOfPaper = errorPresentation{
		Title:       "Out of Paper",
		Description: "The printer has run out of paper.",
		Instruction: defaultErrorInstruction,
	}
	errPresTonerEmpty = errorPresentation{
		Title:       "Toner Empty",
		Description: "The printer has run out of toner.",
		Instruction: defaultErrorInstruction,
	}
	errPresPrinterOffline = errorPresentation{
		Title:       "Printer Offline",
		Description: "The printer is currently disconnected.",
		Instruction: defaultErrorInstruction,
	}
	errPresOutputTrayFull = errorPresentation{
		Title:       "Output Tray Full",
		Description: "The printer output tray is full.",
		Instruction: defaultErrorInstruction,
	}
	errPresPrinterUnavailable = errorPresentation{
		Title:       "Printer Unavailable",
		Description: "The printer is temporarily unable to print.",
		Instruction: defaultErrorInstruction,
	}
	errPresPrinterError = errorPresentation{
		Title:       "Printer Error",
		Description: "The printer has encountered a technical issue.",
		Instruction: defaultErrorInstruction,
	}
	errPresConnectionLost = errorPresentation{
		Title:       "Connection Lost",
		Description: "Unable to connect to XeroxGo services.",
		Instruction: defaultErrorInstruction,
	}
	errPresTemporarilyUnavailable = errorPresentation{
		Title:       "Temporarily Unavailable",
		Description: "Printing is temporarily unavailable.",
		Instruction: defaultErrorInstruction,
	}
	errPresSystemError = errorPresentation{
		Title:       "System Error",
		Description: "The machine has encountered a technical issue.",
		Instruction: defaultErrorInstruction,
	}

	errPresDownloadFailed = errorPresentation{
		Title:       "Download Failed",
		Description: "Unable to download your document for printing.",
		Instruction: defaultErrorInstruction,
	}
	errPresPrintingFailed = errorPresentation{
		Title:       "Printing Failed",
		Description: "Your print job could not be completed.",
		Instruction: defaultErrorInstruction,
	}
	errPresPrintingInterrupted = errorPresentation{
		Title:       "Printing Interrupted",
		Description: "Your print job was interrupted before completion.",
		Instruction: defaultErrorInstruction,
	}
)

// collectConfirmedFaultKinds returns the set of distinct confirmed printer fault categories
// from authoritative PrinterHealth fields, deduplicating repeated observations across sources
// and ignoring operational consequences (such as queue_stopped or generic marker_empty) when a
// more specific confirmed physical fault already accounts for them.
func collectConfirmedFaultKinds(snap contracts.PrinterHealth) (faults map[string]bool, recoveryActive bool) {
	faults = make(map[string]bool)
	queueStopped := false
	hardwareError := false
	markerEmpty := false

	if snap.PaperJam {
		faults["paper_jam"] = true
	}
	if snap.CoverOpen {
		faults["cover_open"] = true
	}
	if snap.OutputBinFull {
		faults["output_tray_full"] = true
	}
	tray := strings.ToUpper(strings.TrimSpace(snap.PaperTrayStatus))
	if tray == "EMPTY" {
		faults["out_of_paper"] = true
	}
	if snap.TonerLevelKnown && snap.TonerLevelPercent == 0 {
		faults["toner_empty"] = true
	}

	for _, r := range snap.BlockingReasons {
		code := strings.ToLower(strings.TrimSpace(r.Code))
		switch code {
		case "recovery_barrier_active":
			recoveryActive = true
		case "paper_jam":
			faults["paper_jam"] = true
		case "cover_open":
			faults["cover_open"] = true
		case "output_bin_full":
			faults["output_tray_full"] = true
		case "paper_empty", "media_empty":
			faults["out_of_paper"] = true
		case "toner_empty":
			faults["toner_empty"] = true
		case "marker_empty":
			markerEmpty = true
		case "queue_stopped":
			queueStopped = true
		case "hardware_error":
			hardwareError = true
		case "snmp_offline", "cups_offline", "offline", "queue_offline":
			faults["printer_offline"] = true
		default:
			if code != "" {
				faults["printer_error"] = true
			}
		}
	}

	if markerEmpty && !faults["toner_empty"] {
		faults["printer_error"] = true
	}

	state := strings.ToUpper(strings.TrimSpace(snap.State))
	if state == "OFFLINE" || (len(faults) == 0 && !recoveryActive && !snap.Online && snap.EvaluatedHealth != contracts.EvaluatedHealthUnverified &&
		state != "UNKNOWN" && state != "" && state != "IDLE" && state != "PRINTING" && state != "READY" && state != "WARMING_UP" && state != "ERROR") {
		faults["printer_offline"] = true
	}
	if len(faults) == 0 && (queueStopped || hardwareError) {
		faults["printer_error"] = true
	}
	if len(faults) == 0 && !recoveryActive && (state == "ERROR" || snap.EvaluatedHealth == contracts.EvaluatedHealthFault) {
		faults["printer_error"] = true
	}
	return faults, recoveryActive
}

func mapSingleFaultKind(kind string) errorPresentation {
	switch kind {
	case "paper_jam":
		return errPresPaperJam
	case "out_of_paper":
		return errPresOutOfPaper
	case "toner_empty":
		return errPresTonerEmpty
	case "printer_offline":
		return errPresPrinterOffline
	case "output_tray_full":
		return errPresOutputTrayFull
	case "cover_open":
		return errPresPrinterUnavailable
	case "printer_error":
		return errPresPrinterError
	default:
		return errPresPrinterUnavailable
	}
}

// resolveServiceErrorPresentation maps authoritative machine/service readiness inputs to
// the approved customer-facing error presentation.
func resolveServiceErrorPresentation(
	snap contracts.PrinterHealth,
	cloudDisconnected bool,
	hardwareFaultActive bool,
	persistenceBlocked bool,
	now time.Time,
) errorPresentation {
	if cloudDisconnected {
		return errPresConnectionLost
	}
	if persistenceBlocked {
		return errPresSystemError
	}

	faults, recoveryActive := collectConfirmedFaultKinds(snap)
	if len(faults) > 1 {
		return errPresPrinterUnavailable
	}
	if len(faults) == 1 {
		for k := range faults {
			return mapSingleFaultKind(k)
		}
	}
	if recoveryActive {
		return errPresTemporarilyUnavailable
	}
	if hardwareFaultActive {
		return errPresPrinterError
	}

	decision := contracts.EvaluateHealthAvailability(snap, now, DefaultTelemetryMaxAge)
	switch decision.Code {
	case "TELEMETRY_UNVERIFIED", "TELEMETRY_STALE", "PAPER_UNKNOWN", "MALFORMED_TELEMETRY", "EXECUTION_UNSAFE":
		return errPresTemporarilyUnavailable
	case "PRINTER_NOT_ACCEPTING":
		return errPresPrinterUnavailable
	case "INSUFFICIENT_PAPER":
		tray := strings.ToUpper(strings.TrimSpace(snap.PaperTrayStatus))
		if tray == "EMPTY" || (snap.InventoryCalibrated && snap.ConfiguredTrayCapacity > 0 && snap.EstimatedSheets <= 0 && tray != "UNKNOWN" && tray != "CHECK_PRINTER") {
			return errPresOutOfPaper
		}
		return errPresPrinterUnavailable
	case "PRINTER_ERROR":
		return errPresPrinterError
	default:
		return errPresTemporarilyUnavailable
	}
}

// resolveJobErrorPresentation maps a print job failure path to the approved customer-facing
// error presentation without exposing raw diagnostics or financial/order details.
func resolveJobErrorPresentation(
	snap contracts.PrinterHealth,
	hardwareFaultActive bool,
	jobSubmitted bool,
	isDownloadFailure bool,
) errorPresentation {
	faults, _ := collectConfirmedFaultKinds(snap)
	if len(faults) > 1 {
		return errPresPrinterUnavailable
	}
	if len(faults) == 1 {
		for k := range faults {
			return mapSingleFaultKind(k)
		}
	}
	if hardwareFaultActive {
		return errPresPrinterError
	}
	if isDownloadFailure {
		return errPresDownloadFailed
	}
	if jobSubmitted {
		return errPresPrintingInterrupted
	}
	return errPresPrintingFailed
}

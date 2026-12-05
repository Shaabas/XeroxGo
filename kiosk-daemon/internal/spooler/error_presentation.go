package spooler

import (
	"strings"
	"time"

	"xeroxgo/kiosk-daemon/internal/ui_ipc"
	"xeroxgo/pkg/contracts"
)

// Approved stable diagnostic error codes.
const (
	ErrCodePaperJam               = "XG-101"
	ErrCodeOutOfPaper             = "XG-102"
	ErrCodeOutOfToner             = "XG-103"
	ErrCodeOutputTrayFull         = "XG-104"
	ErrCodeCoverOpen              = "XG-105"
	ErrCodePrinterOffline         = "XG-106"
	ErrCodeGenericHardwareFault   = "XG-107"
	ErrCodeMultiplePrinterFaults  = "XG-108"
	ErrCodeTelemetryUnverified    = "XG-201"
	ErrCodeRecoveryBarrier        = "XG-202"
	ErrCodeUnknownPaperInventory  = "XG-203"
	ErrCodePrinterNotAccepting    = "XG-204"
	ErrCodeExecutionSafetyBarrier = "XG-205"
	ErrCodeCloudDisconnected      = "XG-301"
	ErrCodePersistenceFailure     = "XG-302"
	ErrCodeUnclassifiedSystem     = "XG-399"
	ErrCodeDownloadFailed         = "XG-401"
	ErrCodePreSubmissionFailed    = "XG-402"
	ErrCodeExecutionInterrupted   = "XG-403"
)

type errorCopy struct {
	Title       string
	Description string
	Instruction string
}

// Exactly six approved customer-facing presentation sets.
var (
	copyPaperJam = errorCopy{
		Title:       "Paper Jam",
		Description: "A paper jam has been detected inside the printer.",
		Instruction: "Please try again later.",
	}
	copyOutOfPaper = errorCopy{
		Title:       "Out of Paper",
		Description: "The printer has run out of paper.",
		Instruction: "Please try again later.",
	}
	copyOutOfToner = errorCopy{
		Title:       "Out of Toner",
		Description: "The printer has run out of toner.",
		Instruction: "Please try again later.",
	}
	copyOutputTrayFull = errorCopy{
		Title:       "Output Tray Full",
		Description: "The printer output tray is full.",
		Instruction: "Please try again later.",
	}
	copyTemporarilyUnavailable = errorCopy{
		Title:       "Temporarily Unavailable",
		Description: "Printing services are currently unavailable.",
		Instruction: "Please try again later.",
	}
	copyPrintingInterrupted = errorCopy{
		Title:       "Printing Interrupted",
		Description: "Your print job could not be completed.",
		Instruction: "Please check your order status.",
	}
)

// errorPresentation binds one stable diagnostic code to one of the six approved copy sets.
type errorPresentation struct {
	Code string
	Copy errorCopy
}

func (p errorPresentation) screenState() ui_ipc.ScreenState {
	return ui_ipc.ScreenState{
		Mode:             ui_ipc.ModeError,
		Message:          p.Copy.Title,
		Detail:           p.Copy.Description,
		ErrorTitle:       p.Copy.Title,
		ErrorDescription: p.Copy.Description,
		ErrorInstruction: p.Copy.Instruction,
		ErrorCode:        p.Code,
	}
}

var (
	errPresPaperJam               = errorPresentation{Code: ErrCodePaperJam, Copy: copyPaperJam}
	errPresOutOfPaper             = errorPresentation{Code: ErrCodeOutOfPaper, Copy: copyOutOfPaper}
	errPresOutOfToner             = errorPresentation{Code: ErrCodeOutOfToner, Copy: copyOutOfToner}
	errPresOutputTrayFull         = errorPresentation{Code: ErrCodeOutputTrayFull, Copy: copyOutputTrayFull}
	errPresCoverOpen              = errorPresentation{Code: ErrCodeCoverOpen, Copy: copyTemporarilyUnavailable}
	errPresPrinterOffline         = errorPresentation{Code: ErrCodePrinterOffline, Copy: copyTemporarilyUnavailable}
	errPresGenericHardwareFault   = errorPresentation{Code: ErrCodeGenericHardwareFault, Copy: copyTemporarilyUnavailable}
	errPresMultiplePrinterFaults  = errorPresentation{Code: ErrCodeMultiplePrinterFaults, Copy: copyTemporarilyUnavailable}
	errPresTelemetryUnverified    = errorPresentation{Code: ErrCodeTelemetryUnverified, Copy: copyTemporarilyUnavailable}
	errPresRecoveryBarrier        = errorPresentation{Code: ErrCodeRecoveryBarrier, Copy: copyTemporarilyUnavailable}
	errPresUnknownPaperInventory  = errorPresentation{Code: ErrCodeUnknownPaperInventory, Copy: copyTemporarilyUnavailable}
	errPresPrinterNotAccepting    = errorPresentation{Code: ErrCodePrinterNotAccepting, Copy: copyTemporarilyUnavailable}
	errPresExecutionSafetyBarrier = errorPresentation{Code: ErrCodeExecutionSafetyBarrier, Copy: copyTemporarilyUnavailable}
	errPresCloudDisconnected      = errorPresentation{Code: ErrCodeCloudDisconnected, Copy: copyTemporarilyUnavailable}
	errPresPersistenceFailure     = errorPresentation{Code: ErrCodePersistenceFailure, Copy: copyTemporarilyUnavailable}
	errPresMaintenance            = errorPresentation{
		Code: "XG-504",
		Copy: errorCopy{
			Title:       "Kiosk Under Maintenance",
			Description: "Temporarily unavailable for servicing.",
			Instruction: "Please check back shortly or use another kiosk.",
		},
	}
	errPresUnclassifiedSystem   = errorPresentation{Code: ErrCodeUnclassifiedSystem, Copy: copyTemporarilyUnavailable}
	errPresDownloadFailed       = errorPresentation{Code: ErrCodeDownloadFailed, Copy: copyPrintingInterrupted}
	errPresPreSubmissionFailed  = errorPresentation{Code: ErrCodePreSubmissionFailed, Copy: copyPrintingInterrupted}
	errPresExecutionInterrupted = errorPresentation{Code: ErrCodeExecutionInterrupted, Copy: copyPrintingInterrupted}
)

// collectConfirmedFaultKinds returns the set of distinct confirmed printer fault categories
// from authoritative PrinterHealth fields, deduplicating repeated observations across sources
// and ignoring operational consequences (such as queue_stopped or generic hardware_error) when
// a more specific confirmed physical fault already accounts for them.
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
		return errPresOutOfToner
	case "output_tray_full":
		return errPresOutputTrayFull
	case "cover_open":
		return errPresCoverOpen
	case "printer_offline":
		return errPresPrinterOffline
	case "printer_error":
		return errPresGenericHardwareFault
	default:
		return errPresGenericHardwareFault
	}
}

// resolveServiceErrorPresentation maps authoritative machine/service readiness inputs to
// the approved consolidated customer-facing presentation and stable XG-XXX error code.
func resolveServiceErrorPresentation(
	snap contracts.PrinterHealth,
	cloudDisconnected bool,
	hardwareFaultActive bool,
	persistenceBlocked bool,
	now time.Time,
) errorPresentation {
	if snap.MaintenanceActive || (snap.MaintenanceState != "" && snap.MaintenanceState != contracts.MaintenanceNone) {
		return errPresMaintenance
	}
	if cloudDisconnected {
		return errPresCloudDisconnected
	}
	if persistenceBlocked {
		return errPresPersistenceFailure
	}

	faults, recoveryActive := collectConfirmedFaultKinds(snap)
	if len(faults) > 1 {
		return errPresMultiplePrinterFaults
	}
	if len(faults) == 1 {
		for k := range faults {
			return mapSingleFaultKind(k)
		}
	}
	if recoveryActive {
		return errPresRecoveryBarrier
	}
	if hardwareFaultActive {
		return errPresGenericHardwareFault
	}

	decision := contracts.EvaluateHealthAvailability(snap, now, DefaultTelemetryMaxAge)
	switch decision.Code {
	case "TELEMETRY_UNVERIFIED", "TELEMETRY_STALE":
		return errPresTelemetryUnverified
	case "PAPER_UNKNOWN":
		return errPresUnknownPaperInventory
	case "EXECUTION_UNSAFE":
		return errPresExecutionSafetyBarrier
	case "PRINTER_NOT_ACCEPTING":
		return errPresPrinterNotAccepting
	case "INSUFFICIENT_PAPER":
		tray := strings.ToUpper(strings.TrimSpace(snap.PaperTrayStatus))
		if tray == "EMPTY" || (snap.InventoryCalibrated && snap.ConfiguredTrayCapacity > 0 && snap.EstimatedSheets <= 0 && tray != "UNKNOWN" && tray != "CHECK_PRINTER") {
			return errPresOutOfPaper
		}
		return errPresUnknownPaperInventory
	case "PRINTER_ERROR":
		return errPresGenericHardwareFault
	case "MALFORMED_TELEMETRY":
		return errPresUnclassifiedSystem
	default:
		return errPresUnclassifiedSystem
	}
}

// resolveJobErrorPresentation maps a print job failure path to the approved consolidated
// customer-facing presentation and stable XG-XXX error code.
func resolveJobErrorPresentation(
	snap contracts.PrinterHealth,
	hardwareFaultActive bool,
	jobSubmitted bool,
	isDownloadFailure bool,
) errorPresentation {
	faults, recoveryActive := collectConfirmedFaultKinds(snap)
	if len(faults) > 1 {
		return errPresMultiplePrinterFaults
	}
	if len(faults) == 1 {
		for k := range faults {
			return mapSingleFaultKind(k)
		}
	}
	if recoveryActive {
		return errPresRecoveryBarrier
	}
	if hardwareFaultActive {
		return errPresGenericHardwareFault
	}
	if isDownloadFailure {
		return errPresDownloadFailed
	}
	if jobSubmitted {
		return errPresExecutionInterrupted
	}
	return errPresPreSubmissionFailed
}

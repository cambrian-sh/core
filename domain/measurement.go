package domain

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// MeasurementContext is how an observed value was measured (ADR-0161 D4): the
// instrument and its calibration / MSA status by reference, the method, the
// sample and repeat, the aggregation window and statistic, n, the spread, the
// uncertainty with its kind and the detection limits. Optional at ingest (nil =
// not stated); a method that needs it declares it mandatory (ADR-0164).
// Stored with the observation (observations.measurement) and shown with the
// object's current value.
type MeasurementContext struct {
	// Instrument names the measuring device by reference ("gauge/G7").
	Instrument string `json:"instrument,omitempty"`
	// InstrumentStatus references the instrument's calibration / MSA record
	// in force for this measurement ("calibration/CAL-2026-114").
	InstrumentStatus string `json:"instrument_status,omitempty"`
	// Method names the measurement method or procedure.
	Method string `json:"method,omitempty"`
	// Sample identifies the sample or specimen measured.
	Sample string `json:"sample,omitempty"`
	// Repeat is the repeat number within a series of measurements of one
	// sample (0 = not stated).
	Repeat int `json:"repeat,omitempty"`
	// Window is the aggregation window the value summarises (0 = a single
	// reading or not stated).
	Window time.Duration `json:"window,omitempty"`
	// Statistic is how the value summarises the window: one of
	// MeasurementStatistics ("" = a single reading or not stated).
	Statistic string `json:"statistic,omitempty"`
	// N is the number of readings behind the value; > 0 when the context is
	// stated.
	N int `json:"n"`
	// Spread is the readings' standard deviation (>= 0).
	Spread float64 `json:"spread,omitempty"`
	// Uncertainty is the measurement uncertainty in the value's unit, of the
	// kind UncertaintyKind (required when Uncertainty is set).
	Uncertainty     float64 `json:"uncertainty,omitempty"`
	UncertaintyKind string  `json:"uncertainty_kind,omitempty"`
	// DetectionLow / DetectionHigh are the method's detection limits (nil =
	// not stated); low <= high when both are.
	DetectionLow  *float64 `json:"detection_low,omitempty"`
	DetectionHigh *float64 `json:"detection_high,omitempty"`
}

// MeasurementStatistics are the statistic names a MeasurementContext may carry.
var MeasurementStatistics = map[string]bool{
	"mean": true, "median": true, "min": true, "max": true, "last": true, "sum": true, "stddev": true,
}

// MeasurementUncertaintyKinds are the uncertainty kinds: a standard
// uncertainty, an expanded uncertainty with coverage factor k = 2, or a range
// (half-width).
var MeasurementUncertaintyKinds = map[string]bool{
	"standard": true, "expanded_k2": true, "range": true,
}

// ErrMeasurementInvalid is wrapped by every MeasurementContext.Validate refusal.
var ErrMeasurementInvalid = errors.New("invalid measurement context")

// Validate refuses a context that cannot be true or cannot be read: n <= 0,
// a negative spread, repeat or window, an unknown statistic, an uncertainty
// without a known kind, a non-finite number, or a low detection limit above
// the high one. A nil context is valid (optional at ingest).
func (m *MeasurementContext) Validate() error {
	if m == nil {
		return nil
	}
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrMeasurementInvalid, fmt.Sprintf(format, args...))
	}
	if m.N <= 0 {
		return refuse("n must be > 0 (got %d)", m.N)
	}
	for name, v := range map[string]float64{"spread": m.Spread, "uncertainty": m.Uncertainty} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return refuse("%s must be a finite number", name)
		}
		if v < 0 {
			return refuse("%s must be >= 0 (got %v)", name, v)
		}
	}
	if m.Repeat < 0 {
		return refuse("repeat must be >= 0 (got %d)", m.Repeat)
	}
	if m.Window < 0 {
		return refuse("window must be >= 0 (got %s)", m.Window)
	}
	if m.Statistic != "" && !MeasurementStatistics[m.Statistic] {
		return refuse("unknown statistic %q (known: %s)", m.Statistic, knownNames(MeasurementStatistics))
	}
	if m.Uncertainty != 0 || m.UncertaintyKind != "" {
		if !MeasurementUncertaintyKinds[m.UncertaintyKind] {
			return refuse("unknown uncertainty kind %q (known: %s)", m.UncertaintyKind, knownNames(MeasurementUncertaintyKinds))
		}
	}
	for name, p := range map[string]*float64{"detection_low": m.DetectionLow, "detection_high": m.DetectionHigh} {
		if p != nil && (math.IsNaN(*p) || math.IsInf(*p, 0)) {
			return refuse("%s must be a finite number", name)
		}
	}
	if m.DetectionLow != nil && m.DetectionHigh != nil && *m.DetectionLow > *m.DetectionHigh {
		return refuse("detection_low %v is above detection_high %v", *m.DetectionLow, *m.DetectionHigh)
	}
	return nil
}

func knownNames(set map[string]bool) string {
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

package store

// Review intensity bounds how many reviewer groups one review may run when
// the diff is too large for a single survey.
const (
	IntensityLight  = "light"
	IntensityMedium = "medium"
	IntensityHeavy  = "heavy"
)

// ValidIntensity reports whether s is empty (default) or a known intensity.
func ValidIntensity(s string) bool {
	switch s {
	case "", IntensityLight, IntensityMedium, IntensityHeavy:
		return true
	}
	return false
}

// ResolveIntensity picks the per-request intensity, then the configured one,
// then light.
func ResolveIntensity(configured, requested string) string {
	if requested != "" {
		return requested
	}
	if configured != "" {
		return configured
	}
	return IntensityLight
}

// IntensityMaxGroups returns the reviewer group cap for an intensity; 0 means
// no cap.
func IntensityMaxGroups(intensity string) int {
	switch intensity {
	case IntensityMedium:
		return 12
	case IntensityHeavy:
		return 0
	default:
		return 6
	}
}

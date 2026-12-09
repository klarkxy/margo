package store

const (
	IntensityLight  = "light"
	IntensityMedium = "medium"
	IntensityHeavy  = "heavy"
)

func ValidIntensity(s string) bool {
	switch s {
	case "", IntensityLight, IntensityMedium, IntensityHeavy:
		return true
	}
	return false
}

func ResolveIntensity(configured, requested string) string {
	if requested != "" {
		return requested
	}
	if configured != "" {
		return configured
	}
	return IntensityLight
}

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

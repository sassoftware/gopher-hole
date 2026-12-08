//go:build windows

package monitor

func GetMemoryAvailability() float64 {
	return -1.0
}

func GetCPUAvailability() float64 {
	return -1.0
}

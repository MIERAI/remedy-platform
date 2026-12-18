//go:build !race

package server

// raceDetector: the tests run with -race (a large run that only measures memory and time is skipped: too slow).
const raceDetector = false

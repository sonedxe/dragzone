//go:build !darwin

package main

// universalBinary is only meaningful for macOS universal builds.
func universalBinary() bool { return false }

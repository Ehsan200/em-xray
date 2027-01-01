//go:build !linux

package spoof

func knowsMD5() bool { return false }

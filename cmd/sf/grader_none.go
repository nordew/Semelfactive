//go:build !humanchecker

package main

// handWritten is nil until the build includes the hand-written checker
func handWritten() grader { return nil }

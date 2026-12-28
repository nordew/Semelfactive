//go:build humanchecker

package main

import "github.com/nordew/semelfactive/internal/checker"

func handWritten() grader { return checker.Grade }

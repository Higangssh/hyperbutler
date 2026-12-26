//go:build windows

package main

import (
	"errors"

	"github.com/Higangssh/hyperbutler/internal/ordinary"
)

// The engine and the sandbox manager never run with administrator rights that the user's other
// programs do not have: they do what any program of the user asks. Variables for the tests.
var (
	lowerRights = ordinary.Lower
	elevated    = ordinary.Elevated
)

var errElevated = errors.New("this does not run with administrator rights; hyperbutler starts it without them, also from an administrator's terminal")

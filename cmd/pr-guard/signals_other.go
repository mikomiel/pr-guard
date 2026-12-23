//go:build !unix

package main

import "os"

// No backend program runs here. Some of these systems lack the other signals.
func stopSignals() []os.Signal { return []os.Signal{os.Interrupt} }

func catchPipeSignal() {}

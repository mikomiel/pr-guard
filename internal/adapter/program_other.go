//go:build !unix

package adapter

import "os"

// NewProgram refuses every program here, so the function below never runs.
const programsSupported = false

func exitStatus(*os.ProcessState) string { return "" }

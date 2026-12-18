package main

import "os"

// peakMemory is not known on Windows, where the tests that ask skip.
func peakMemory(*os.ProcessState) int64 { return 0 }

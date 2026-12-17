//go:build !unix

package main

// dataLimit is 0 where the OS has no data-segment limit: on Windows the job
// object's memory limit stops the stand-in from outside.
func dataLimit() uint64 { return 0 }

// dataUsed is never asked for without a data-segment limit.
func dataUsed() uint64 { return 0 }

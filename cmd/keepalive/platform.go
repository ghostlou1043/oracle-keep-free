package main

import "runtime"

func runtimeUnsupported() bool { return runtime.GOOS != "linux" }

//go:build stock

package main

import "os"

func main() { verify(os.Args[1], "stock v0.38.21", nil) }

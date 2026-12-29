//go:build !unix

package config

import "os"

func checkOwnership(string, os.FileInfo) error { return nil }

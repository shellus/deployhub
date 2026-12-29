//go:build race && unix

package e2e

// go test -race 时被测二进制同样启用竞态检测。
var buildFlags = []string{"-race"}

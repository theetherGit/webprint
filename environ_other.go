//go:build !linux

package main

func hideEnviron() {} // there is no /proc to read it from

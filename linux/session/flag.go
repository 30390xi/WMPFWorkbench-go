//go:build unix

package session

import "strings"

// FlagList collects the values of a repeated command-line flag. Use it with
// flag.Var to pass extra arguments to the host:
//
//	var hostArgs session.FlagList
//	flag.Var(&hostArgs, "host-arg", "argument passed to the host; repeatable")
type FlagList []string

func (l *FlagList) String() string { return strings.Join(*l, " ") }

func (l *FlagList) Set(value string) error {
	*l = append(*l, value)
	return nil
}

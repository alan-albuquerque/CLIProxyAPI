package executor

import (
	"strings"

	log "github.com/sirupsen/logrus"
)

// restoreLostPrefix restores a tool name that came back without its virtual
// server or with something else in that place, such as "quiz_Read" or
// "mcp__quiz_Read__quiz_Read" for "mcp__<virtual>__quiz_Read". The whole name, or
// the part after its last "__", must equal the tool part of exactly one alias.
// A tool that the client itself declared by the returned name is left alone.
func (resolver claudeMCPAliasResolver) restoreLostPrefix(name string) (string, bool) {
	tail := name
	if index := strings.LastIndex(name, "__"); index >= 0 {
		tail = name[index+len("__"):]
	}
	restored := ""
	matches := 0
	for _, entry := range resolver.aliases {
		if entry.original == name {
			return "", false
		}
		if tool := entry.parts.toolID + "_" + entry.parts.semantic; tool == name || tool == tail {
			restored = entry.original
			matches++
		}
	}
	if matches != 1 {
		return "", false
	}
	log.Debugf("claude oauth mcp alias: recovered %q as %q via the tool part of its alias", name, restored)
	return restored, true
}

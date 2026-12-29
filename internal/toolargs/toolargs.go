// Package toolargs holds the one marker shared by the provider adapters, which
// parse tool-call JSON, and the agent, which refuses to run a call that did not
// parse. It is its own package so that neither has to import the other.
package toolargs

// MalformedKey is the argument name under which a provider adapter records that
// a tool call's arguments were not valid JSON.
const MalformedKey = "_pi_malformed_tool_args"

// Error reports the parse error recorded in args, if any.
func Error(args map[string]any) (string, bool) {
	msg, ok := args[MalformedKey].(string)
	return msg, ok && msg != ""
}

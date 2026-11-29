package toolresult

// LogService is supplied by the build_logs plugin. A handled result with no
// excerpt keeps its full text and does not need a model decision.
const LogService = "tool.build_logs"

// QuietService selects receipt-aware history accounting and protects recovery outputs.
const QuietService = "history.quiet_receipts"

type LogPruner func(name, arguments, output string) (excerpt string, handled bool)

// QualifiedName retains a custom namespace so its tools cannot impersonate built-ins.
func QualifiedName(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return namespace + "." + name
}

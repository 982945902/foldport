package toolresult

import "context"

const TrimService = "tool.output_trim"

// TrimByteThreshold is the largest result that skips model classification by size.
const TrimByteThreshold = 512

// QuietService selects receipt-aware history accounting and protects recovery outputs.
const QuietService = "history.quiet_receipts"

type TrimInput struct{ Tool, Arguments, Text string }

// Trimmer returns validated selections keyed by zero-based candidate index.
type Trimmer func(context.Context, string, []TrimInput) map[int][]LineRange

// QualifiedName retains a custom namespace so its tools cannot impersonate built-ins.
func QualifiedName(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return namespace + "." + name
}

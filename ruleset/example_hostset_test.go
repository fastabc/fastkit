package ruleset_test

import (
	"fmt"

	"github.com/fastabc/fastkit/ruleset"
)

func ExampleCompileHostSet() {
	hosts := ruleset.CompileHostSet(
		[]string{"api.example"},
		[]string{"internal.example"},
		nil,
	)
	fmt.Println(hosts.Match("API.example."))
	fmt.Println(hosts.MatchNormalized("a.internal.example"))
	fmt.Println(hosts.MatchNormalized("internal.example"))
	// Output:
	// true
	// true
	// false
}

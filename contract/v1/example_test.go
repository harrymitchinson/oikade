package contract_test

import (
	"fmt"

	"oikade.dev/contract/v1"
)

// A plugin's topics are all under its root.
func ExampleRoot() {
	root := contract.NewRoot("simswitch")
	fmt.Println(root.Status())
	fmt.Println(root.Devices())
	fmt.Println(root.Availability("relay-1"))
	fmt.Println(root.State("relay-1"))
	fmt.Println(root.Set("relay-1"))
	// Output:
	// oikade/v1/simswitch/status
	// oikade/v1/simswitch/devices
	// oikade/v1/simswitch/relay-1/availability
	// oikade/v1/simswitch/relay-1/state
	// oikade/v1/simswitch/relay-1/set
}

// A set command changes one or more of a device's capabilities, in the contract's order: an off
// first, then the rest, then an on.
func ExampleRoot_ParseSet() {
	root := contract.NewRoot("simswitch")
	cmd, ok, err := root.ParseSet(root.Set("relay-1"), []byte(`{"on": true, "brightness": 40}`))
	fmt.Println(cmd.ID, cmd.Values, ok, err)

	_, _, err = root.ParseSet(root.Set("relay-1"), []byte(`{"on": true, "on": false}`))
	fmt.Println(err)
	// Output:
	// relay-1 [{brightness 40} {on true}] true <nil>
	// set payload has on twice
}

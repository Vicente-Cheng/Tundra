// Command render-heartbeat renders a provider's writer Pod without API access.
package main

import (
	"encoding/json"
	"flag"
	"io"
	"log"
	"os"

	"github.com/Vicente-Cheng/Tundra/pkg/provider"
)

func main() {
	ns := flag.String("release-namespace", "", "trusted Tundra namespace")
	export := flag.String("export-uid", "", "enrolled NFSExport UID")
	lease := flag.String("lease-uid", "", "pinned Lease UID")
	flag.Parse()

	var input provider.HeartbeatInput
	decoder := json.NewDecoder(os.Stdin)
	// Fail closed instead of silently dropping unsupported writer fields.
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		log.Fatal(err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		log.Fatal("expected one heartbeat input")
	}
	pod, err := input.Render(*ns, *export, *lease)
	if err != nil {
		log.Fatal(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(pod); err != nil {
		log.Fatal(err)
	}
}

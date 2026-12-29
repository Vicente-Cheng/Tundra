// Command tundra-fence runs on the infrastructure authority host, outside the cluster.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/Vicente-Cheng/Tundra/internal/fencehost"
	"github.com/Vicente-Cheng/Tundra/internal/fencing"
)

func run() error {
	dir := flag.String("dir", "", "absolute private transfer directory below the authority root")
	adapter := flag.String("adapter", "", "absolute path to the trusted infrastructure adapter")
	namespace := flag.String("namespace", "", "Tundra release namespace")
	flag.Parse()
	if flag.NArg() != 1 {
		return errors.New("expected one Standard HA command")
	}
	const maxInput = 1 << 20
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxInput+1))
	if err != nil {
		return err
	}
	if len(data) > maxInput {
		return fencing.ErrDenied
	}
	return fencehost.Run(*dir, *adapter, *namespace, flag.Arg(0), data)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, fencing.ErrDenied) || errors.Is(err, fencing.ErrConflict) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

// Command tundra-supervisor drives one externally authorized Standard HA transfer.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/Vicente-Cheng/Tundra/internal/fencehost"
)

func main() {
	dir := flag.String("dir", "", "absolute private transfer directory below the authority root")
	adapter := flag.String("adapter", "", "absolute path to the trusted infrastructure adapter")
	namespace := flag.String("namespace", "", "Tundra release namespace")
	flag.Parse()
	if flag.NArg() != 0 {
		log.Fatal("unexpected arguments")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := fencehost.Supervise(ctx, *dir, *adapter, *namespace); err != nil {
		log.Fatal(err)
	}
}

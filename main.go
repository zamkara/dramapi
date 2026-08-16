package main

import (
	"flag"
	"log"

	"dramabox/internal/dbx"
)

func main() {
	addr := flag.String("addr", ":8787", "listen address, e.g. :8787 or 127.0.0.1:8787")
	flag.Parse()

	srv := dbx.NewServer(*addr)
	if err := srv.Run(); err != nil {
		log.Fatal(err)
	}
}

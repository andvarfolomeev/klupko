// Command klupko is a language server that turns an editor into a linked-notes tool:
// [[wikilinks]], backlinks, tags, rename with link updates and a live graph in the browser.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/andvarfolomeev/klupko/internal/lsp"
)

func main() {
	version := flag.Bool("version", false, "print version and exit")
	logFile := flag.String("log", "", "write logs to this file (default: stderr)")
	flag.Bool("stdio", true, "talk LSP over stdin/stdout (the only transport; accepted for editor compatibility)")
	flag.Parse()

	if *version {
		fmt.Println("klupko", lsp.Version)
		return
	}
	log.SetPrefix("klupko: ")
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			log.Fatal(err)
		}
		defer f.Close()
		log.SetOutput(f)
	} else {
		log.SetOutput(os.Stderr)
	}
	if err := lsp.Serve(os.Stdin, os.Stdout); err != nil {
		log.Fatal(err)
	}
}

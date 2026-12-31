// Command webai serves a chat UI and proxies it to an engine. The engine is
// any OpenAI-compatible server: llama.cpp llama-server, vLLM, Ollama, LM
// Studio, OpenAI, OpenRouter, ...
package main

import (
	"context"
	"embed"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/felixls/webai/cmd"
)

//go:embed web
var webFS embed.FS

func main() {
	web, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cmd.Server(ctx, web); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"

	"github.com/Leevan-Zhang/ssh_mcp/internal/mcptools"
	"github.com/Leevan-Zhang/ssh_mcp/internal/sshmux"
	"github.com/Leevan-Zhang/ssh_mcp/internal/store"
	"github.com/Leevan-Zhang/ssh_mcp/internal/web"
)

var version = "dev"

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	dataDir := flag.String("data", "./data", "data directory")
	baseURL := flag.String("base", "http://localhost:8080", "public base URL shown in UI")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}

	if v := os.Getenv("SMS_ADDR"); v != "" {
		*addr = v
	}
	if v := os.Getenv("SMS_DATA"); v != "" {
		*dataDir = v
	}
	if v := os.Getenv("SMS_BASE_URL"); v != "" {
		*baseURL = v
	}

	st, err := store.Open(*dataDir)
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()

	mux := sshmux.New(st)
	defer mux.Close()

	tools := mcptools.New(st, mux)
	h := web.New(st, mux, *baseURL)

	httpMux := http.NewServeMux()
	httpMux.Handle("/mcp", tools.Handler())
	httpMux.Handle("/mcp/", tools.Handler())
	h.Routes(httpMux)
	httpMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok " + version))
	})

	fmt.Printf("SMS listening on %s (data=%s)\n", *addr, *dataDir)
	log.Fatal(http.ListenAndServe(*addr, httpMux))
}

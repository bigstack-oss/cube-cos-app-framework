package main

import (
	"os"

	"github.com/bigstack-oss/cube-cos-app-framework/cmd"
	log "go-micro.dev/v5/logger"
)

func main() {
	if err := cmd.Execute(); err != nil {
		log.Errorf("%v", err)
		os.Exit(1)
	}
}

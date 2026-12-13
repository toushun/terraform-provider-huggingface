package main

import (
	"context"
	"flag"
	"log"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"

	"github.com/toushun/terraform-provider-huggingface/internal/provider"
)

// Generate docs/ from the schema, examples/ and templates/:
//go:generate go run github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs@v0.25.0 generate --provider-name huggingface

var version = "dev"

func main() {
	debug := flag.Bool("debug", false, "run with support for debuggers like delve")
	flag.Parse()
	err := providerserver.Serve(context.Background(), provider.New(version), providerserver.ServeOpts{
		Address: "registry.terraform.io/toushun/huggingface",
		Debug:   *debug,
	})
	if err != nil {
		log.Fatal(err)
	}
}

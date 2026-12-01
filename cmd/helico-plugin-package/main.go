package main

import (
	"flag"
	"fmt"
	"log"
	"runtime"

	"github.com/run-bigpig/helico-plugins/packaging"
)

func main() {
	var options packaging.Options
	flag.StringVar(&options.GOOS, "goos", runtime.GOOS, "target OS")
	flag.StringVar(&options.GOARCH, "goarch", runtime.GOARCH, "target architecture")
	flag.StringVar(&options.Output, "out", "bin/plugins", "output directory")
	flag.StringVar(&options.Version, "version", "", "require the plugin manifest to match this version")
	flag.Parse()
	if flag.NArg() != 1 {
		log.Fatal("usage: helico-plugin-package [-goos OS] [-goarch ARCH] [-out DIR] [-version VERSION] PLUGIN")
	}
	options.Source, options.Name = ".", flag.Arg(0)
	archive, err := packaging.Build(options)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(archive)
}

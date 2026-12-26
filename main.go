package main

import (
	"embed"

	"woniu4k/internal/app"
)

//go:embed web/*
var assets embed.FS

func main() {
	app.Run(assets)
}

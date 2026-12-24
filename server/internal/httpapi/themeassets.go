package httpapi

import _ "embed"

//go:embed themeassets/netflix/theme.css
var netflixThemeCSS []byte

//go:embed themeassets/netflix/index.js
var netflixThemeJS []byte

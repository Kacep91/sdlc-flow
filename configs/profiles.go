// Package configs встраивает в sdlc профиль по умолчанию
package configs

import _ "embed"

// DefaultProfile читают при запуске без внешнего профиля и при создании его копии
//
//go:embed defaults.json
var DefaultProfile string

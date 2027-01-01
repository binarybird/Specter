package spec

import (
	"time"

	"specter/api"
)

const day = Duration(24 * time.Hour)

func ParseDuration(s string) (Duration, error) { return api.ParseDuration(s) }

func ParseSize(s string) (Size, error) { return api.ParseSize(s) }

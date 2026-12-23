package engine

var newRenames = map[string]func(src, dst string) error{"system": renameNew}

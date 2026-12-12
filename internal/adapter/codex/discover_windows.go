package codex

import "golang.org/x/sys/windows/registry"

func readRegistryCLIPaths() []string {
	var paths []string
	for _, key := range []struct {
		root registry.Key
		path string
	}{
		{registry.CURRENT_USER, `Environment`},
		{registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`},
	} {
		k, err := registry.OpenKey(key.root, key.path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		value, typ, err := k.GetStringValue("CODEX_CLI_PATH")
		k.Close()
		if err != nil {
			continue
		}
		if typ == registry.EXPAND_SZ {
			value, err = registry.ExpandString(value)
			if err != nil {
				continue
			}
		}
		paths = append(paths, value)
	}
	return paths
}

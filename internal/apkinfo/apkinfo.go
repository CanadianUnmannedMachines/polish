// Package apkinfo reads identity information from a folder of split APKs.
package apkinfo

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/shogo82148/androidbinary/apk"
)

// Info describes an app build.
type Info struct {
	Package     string
	VersionName string
	VersionCode int64
	MinSDK      int // 0 if unknown
	BaseAPK     string
	APKs        []string // every .apk in the folder, sorted
	Warnings    []string
}

// ListAPKs returns the .apk files in dir, sorted.
func ListAPKs(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if e.Type().IsRegular() && strings.EqualFold(filepath.Ext(e.Name()), ".apk") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(out)
	return out, nil
}

// baseCandidates orders APKs by how likely they are to be the base APK:
// base.apk first, then files that don't look like config splits, largest
// first.
func baseCandidates(apks []string) []string {
	type c struct {
		path  string
		score int
		size  int64
	}
	var cs []c
	for _, p := range apks {
		name := strings.ToLower(filepath.Base(p))
		score := 1
		switch {
		case name == "base.apk":
			score = 0
		case strings.HasPrefix(name, "split_"), strings.HasPrefix(name, "config."), strings.Contains(name, ".config."):
			score = 2
		}
		var size int64
		if st, err := os.Stat(p); err == nil {
			size = st.Size()
		}
		cs = append(cs, c{p, score, size})
	}
	sort.SliceStable(cs, func(i, j int) bool {
		if cs[i].score != cs[j].score {
			return cs[i].score < cs[j].score
		}
		return cs[i].size > cs[j].size
	})
	out := make([]string, len(cs))
	for i := range cs {
		out[i] = cs[i].path
	}
	return out
}

// Read parses the base APK in dir. The expected package/versionName/
// versionCode come from the folder layout and are used as a fallback (with a
// warning) when the manifest can't be read or disagrees.
func Read(dir, wantPkg, wantName string, wantCode int64) (*Info, error) {
	apks, err := ListAPKs(dir)
	if err != nil {
		return nil, err
	}
	if len(apks) == 0 {
		return nil, fmt.Errorf("no .apk files in %s", dir)
	}
	info := &Info{Package: wantPkg, VersionName: wantName, VersionCode: wantCode, APKs: apks}

	var lastErr error
	for _, p := range baseCandidates(apks) {
		m, err := readManifest(p)
		if err != nil {
			lastErr = err
			continue
		}
		pkg, _ := m.Package.String()
		if pkg == "" {
			continue
		}
		info.BaseAPK = p
		if pkg != wantPkg {
			info.Warnings = append(info.Warnings, fmt.Sprintf("manifest package %q differs from folder %q; using manifest", pkg, wantPkg))
			info.Package = pkg
		}
		if vn, err := m.VersionName.String(); err == nil && vn != "" {
			if vn != wantName {
				info.Warnings = append(info.Warnings, fmt.Sprintf("manifest versionName %q differs from folder %q; using manifest", vn, wantName))
			}
			info.VersionName = vn
		}
		if vc, err := m.VersionCode.Int32(); err == nil && vc != 0 {
			if int64(vc) != wantCode {
				info.Warnings = append(info.Warnings, fmt.Sprintf("manifest versionCode %d differs from folder %d; using manifest", vc, wantCode))
			}
			info.VersionCode = int64(vc)
		}
		if ms, err := m.SDK.Min.Int32(); err == nil {
			info.MinSDK = int(ms)
		}
		if info.MinSDK == 0 {
			info.Warnings = append(info.Warnings, "minSdkVersion not found in manifest; relying on install errors")
		}
		return info, nil
	}
	info.Warnings = append(info.Warnings, fmt.Sprintf("could not parse any APK manifest (%v); using folder names, minSdk unknown", lastErr))
	return info, nil
}

func readManifest(path string) (m apk.Manifest, err error) {
	defer func() {
		// androidbinary can panic on unusual resource tables.
		if r := recover(); r != nil {
			err = fmt.Errorf("parse %s: %v", filepath.Base(path), r)
		}
	}()
	k, err := apk.OpenFile(path)
	if err != nil {
		return m, err
	}
	defer k.Close()
	return k.Manifest(), nil
}

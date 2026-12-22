// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imagediff

import (
	"archive/tar"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"time"
)

// A hard link retains the inode it pointed at when the layer was applied.
// A later layer can replace the target without changing the link.
type entry struct {
	*inode
	layer    int
	hardlink string
}

type inode struct {
	kind         byte
	mode         int64
	uid, gid     int
	major, minor int64
	modified     time.Time
	link         string
	data         [sha256.Size]byte
	attrs        map[string]string
}

func (e entry) equal(other entry) bool {
	return e.kind == other.kind && e.mode == other.mode &&
		e.uid == other.uid && e.gid == other.gid && e.major == other.major && e.minor == other.minor &&
		e.modified.Equal(other.modified) && e.link == other.link && e.data == other.data &&
		maps.Equal(e.attrs, other.attrs)
}

type filesystem map[string]entry

// Compare the surviving names of each inode, independent of which one the
// tar writer used as its link target. Replacing a file with identical bytes
// can still detach it from another file used by the worker.
func (tree filesystem) linkGroups() map[*inode][]string {
	groups := make(map[*inode][]string)
	for _, item := range tree {
		if item.hardlink != "" {
			groups[item.inode] = nil
		}
	}
	if len(groups) == 0 {
		return nil
	}
	for name, item := range tree {
		if names, ok := groups[item.inode]; ok {
			groups[item.inode] = append(names, name)
		}
	}
	for node, names := range groups {
		if len(names) == 1 {
			delete(groups, node)
		} else {
			slices.Sort(names)
		}
	}
	return groups
}

func newFilesystem() filesystem {
	return filesystem{"/": implicitDir(-1)}
}

func implicitDir(layer int) entry {
	return entry{inode: &inode{kind: tar.TypeDir, mode: -1}, layer: layer}
}

func memberPath(name string) (string, error) {
	name = strings.TrimPrefix(strings.TrimSuffix(name, "/"), "./")
	if !fs.ValidPath(name) {
		return "", fmt.Errorf("invalid layer path %q", name)
	}
	return path.Join("/", name), nil
}

func readInode(h *tar.Header, r io.Reader) (*inode, error) {
	node := &inode{
		kind: h.Typeflag, mode: h.Mode, uid: h.Uid, gid: h.Gid, major: h.Devmajor, minor: h.Devminor,
		modified: h.ModTime, link: h.Linkname,
	}
	for key, value := range h.PAXRecords {
		if strings.HasPrefix(key, "SCHILY.") || strings.HasPrefix(key, "LIBARCHIVE.") {
			if node.attrs == nil {
				node.attrs = make(map[string]string)
			}
			node.attrs[key] = value
		}
	}
	switch h.Typeflag {
	case tar.TypeReg:
		hash := sha256.New()
		if _, err := io.Copy(hash, r); err != nil {
			return nil, err
		}
		copy(node.data[:], hash.Sum(nil))
	case tar.TypeDir, tar.TypeSymlink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
	default:
		return nil, fmt.Errorf("unsupported tar type %d for %q", h.Typeflag, h.Name)
	}
	return node, nil
}

// Apply whiteouts only to lower layers. Their order relative to new files
// in the same tar stream has no effect.
func (tree filesystem) apply(r io.Reader, index int) error {
	upper := filesystem{}
	hide := make(map[string]bool)
	opaque := make(map[string]bool)
	tr := tar.NewReader(r)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, err := memberPath(header.Name)
		if err != nil {
			return err
		}
		base := path.Base(name)
		if base == ".wh..wh..opq" {
			opaque[path.Dir(name)] = true
			continue
		}
		if victim, ok := strings.CutPrefix(base, ".wh."); ok {
			if victim == "" || victim == "." || victim == ".." {
				return fmt.Errorf("invalid whiteout %q", name)
			}
			hide[path.Join(path.Dir(name), victim)] = true
			continue
		}
		if _, exists := upper[name]; exists || (name == "/" && header.Typeflag != tar.TypeDir) {
			return fmt.Errorf("duplicate or invalid layer entry %q", name)
		}
		if lower, found := tree[name]; found && lower.kind == tar.TypeDir && header.Typeflag != tar.TypeDir {
			hide[name] = true
		}
		item := entry{layer: index}
		if header.Typeflag == tar.TypeLink {
			item.hardlink, err = memberPath(header.Linkname)
		} else {
			item.inode, err = readInode(header, tr)
		}
		if err != nil {
			return err
		}
		upper[name] = item
	}

	if len(hide)+len(opaque) > 0 {
		for name := range tree {
			for p := name; p != "/"; p = path.Dir(p) {
				if hide[p] || opaque[path.Dir(p)] {
					delete(tree, name)
					break
				}
			}
		}
	}
	maps.Copy(tree, upper)
	for name := range upper {
		item := tree[name]
		if item.hardlink != "" {
			target := item
			for depth := 0; target.inode == nil; depth++ {
				if depth >= 40 || target.hardlink == "" {
					return fmt.Errorf("unresolved hard link %q", name)
				}
				target = tree[target.hardlink]
			}
			if target.kind == tar.TypeDir {
				return fmt.Errorf("hard link to directory %q", name)
			}
			item.inode = target.inode
			tree[name] = item
		}
		for parent := path.Dir(name); parent != "/"; parent = path.Dir(parent) {
			if dir, ok := tree[parent]; !ok {
				tree[parent] = implicitDir(index)
			} else if dir.inode == nil || dir.kind != tar.TypeDir {
				return fmt.Errorf("non-directory ancestor %q in layer", parent)
			}
		}
	}
	return nil
}

package stratovirt

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	stateFile  = "state"
	memoryFile = "memory"
	// gpuImagesFilePrefix starts the name of each optional per-device file in
	// which StratoVirt keeps virtio-gpu resource images.
	gpuImagesFilePrefix = "gpu-images-"
)

func packSnapshot(dir, destination string) error {
	out, err := os.Create(destination)
	if err != nil {
		return fmt.Errorf("create snapshot archive: %w", err)
	}
	defer func() {
		if out != nil {
			_ = out.Close()
		}
	}()

	tw := tar.NewWriter(out)

	for _, name := range snapshotFiles(dir) {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("stat snapshot file %s: %w", name, err)
		}

		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return fmt.Errorf("create snapshot header %s: %w", name, err)
		}
		header.Name = name

		if err := tw.WriteHeader(header); err != nil {
			return fmt.Errorf("write snapshot header %s: %w", name, err)
		}

		file, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open snapshot file %s: %w", name, err)
		}
		_, copyErr := io.Copy(tw, file)
		closeErr := file.Close()
		if copyErr != nil {
			return fmt.Errorf("archive snapshot file %s: %w", name, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close snapshot file %s: %w", name, closeErr)
		}
	}

	if err := tw.Close(); err != nil {
		return fmt.Errorf("close snapshot archive: %w", err)
	}
	closeErr := out.Close()
	out = nil
	if closeErr != nil {
		return fmt.Errorf("close snapshot file: %w", closeErr)
	}
	return nil
}

// snapshotFiles returns the required files and the GPU images files in dir.
// An unreadable dir needs no error here: packing fails on the required files.
func snapshotFiles(dir string) []string {
	names := []string{stateFile, memoryFile}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), gpuImagesFilePrefix) {
			names = append(names, entry.Name())
		}
	}
	return names
}

func unpackSnapshot(source, dir string) error {
	in, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open snapshot archive: %w", err)
	}
	defer in.Close()

	tr := tar.NewReader(in)
	found := make(map[string]bool)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read snapshot archive: %w", err)
		}
		if !isSnapshotFile(header.Name) || header.Typeflag != tar.TypeReg {
			return fmt.Errorf("unexpected snapshot archive entry %q", header.Name)
		}

		path := filepath.Join(dir, header.Name)
		out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return fmt.Errorf("create restored snapshot file %s: %w", header.Name, err)
		}
		_, copyErr := io.Copy(out, tr)
		closeErr := out.Close()
		if copyErr != nil {
			return fmt.Errorf("extract snapshot file %s: %w", header.Name, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close restored snapshot file %s: %w", header.Name, closeErr)
		}
		found[header.Name] = true
	}

	for _, name := range []string{stateFile, memoryFile} {
		if !found[name] {
			return fmt.Errorf("snapshot archive is missing %s", name)
		}
	}
	return nil
}

func isSnapshotFile(name string) bool {
	if name == stateFile || name == memoryFile {
		return true
	}
	// Archive entries become paths below the restore directory.
	return strings.HasPrefix(name, gpuImagesFilePrefix) && filepath.Base(name) == name
}

// SnapshotHasBalloon reads only the migration header and device descriptors.
func SnapshotHasBalloon(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	archive := tar.NewReader(file)
	for {
		entry, err := archive.Next()
		if err != nil {
			return false, fmt.Errorf("find snapshot device state: %w", err)
		}
		if entry.Name == stateFile && entry.Typeflag == tar.TypeReg {
			return readBalloonDescriptor(archive)
		}
	}
}

func readBalloonDescriptor(r io.Reader) (bool, error) {
	var header [4096]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return false, err
	}
	size := binary.LittleEndian.Uint64(header[:8])
	if size > uint64(len(header)-8) {
		return false, fmt.Errorf("invalid StratoVirt migration header size %d", size)
	}
	var meta struct {
		Format  string `json:"format"`
		DescLen int    `json:"desc_len"`
	}
	if err := json.Unmarshal(header[8:8+size], &meta); err != nil {
		return false, err
	}
	// Use the same descriptor size bound as StratoVirt's migration header check.
	if meta.Format != "Device" || meta.DescLen <= 0 || meta.DescLen > 1<<20 {
		return false, fmt.Errorf("invalid StratoVirt device descriptor table (format %q, size %d)", meta.Format, meta.DescLen)
	}
	table := make([]byte, meta.DescLen)
	if _, err := io.ReadFull(r, table); err != nil {
		return false, err
	}
	// The table contains consecutive JSON descriptors, optionally padded with NULs.
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimRight(table, "\x00")))
	hasBalloon := false
	for {
		var desc struct {
			Name string `json:"name"`
		}
		if err := dec.Decode(&desc); err != nil {
			if err == io.EOF && dec.InputOffset() > 0 {
				return hasBalloon, nil
			}
			return false, fmt.Errorf("read device descriptor: %w", err)
		}
		if desc.Name == "" {
			return false, fmt.Errorf("missing StratoVirt device descriptor name")
		}
		if desc.Name == "BalloonState" {
			hasBalloon = true
		}
	}
}

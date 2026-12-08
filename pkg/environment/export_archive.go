package environment

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
)

// tarGzDir 把 srcDir 打成 <srcDir>.tar.gz（产物名 = 目录名+tar.gz，根目录保留目录名）。
func tarGzDir(srcDir string, outPath string) error {
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	base := filepath.Base(srcDir)
	err = filepath.Walk(srcDir, func(p string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil || p == srcDir {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		hdr := &tar.Header{
			Name:    filepath.ToSlash(filepath.Join(base, rel)),
			ModTime: fi.ModTime(),
			Mode:    int64(fi.Mode().Perm()),
		}
		if fi.IsDir() {
			hdr.Typeflag = tar.TypeDir
			hdr.Name += "/"
			return tw.WriteHeader(hdr)
		}
		hdr.Typeflag = tar.TypeReg
		fh, err := os.Open(p)
		if err != nil {
			return err
		}
		defer fh.Close()
		// 打开后再取一次大小：walk 与读取之间文件可能被写（导出进程并发落盘），
		// 用旧 size 写 header 会触发 archive/tar: write too long。
		st, serr := fh.Stat()
		if serr != nil {
			return serr
		}
		hdr.Size = st.Size()
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := io.CopyN(tw, fh, hdr.Size); err != nil && err != io.EOF {
			return err
		}
		return nil
	})
	if cerr := tw.Close(); err == nil {
		err = cerr
	}
	if cerr := gz.Close(); err == nil {
		err = cerr
	}
	return err
}

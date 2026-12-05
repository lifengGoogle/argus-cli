// Package local 是一期本机文件接入的 Source 实现（S-3 迁移，行为零变化，AC-19）。
// 安全约束延续：Ref.Path 必须来自 safepath.Resolve 的查表结果（registry 构建期完成）。
package local

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/lifengGoogle/argus-cli/internal/executor/source"
)

// Source 是本机文件接入。
type Source struct{}

// New 构造本机接入（无状态，可多设备共享）。
func New() *Source { return &Source{} }

func (s *Source) Stat(_ context.Context, ref source.Ref) (source.FileInfo, error) {
	fi, err := os.Stat(ref.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return source.FileInfo{}, source.ErrNotFound
		}
		return source.FileInfo{}, source.ErrUnreachable
	}
	return source.FileInfo{Size: fi.Size(), ModTime: fi.ModTime(), IsDir: fi.IsDir()}, nil
}

func (s *Source) List(_ context.Context, ref source.Ref) ([]source.Ref, error) {
	ents, err := os.ReadDir(ref.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, source.ErrNotFound
		}
		return nil, source.ErrUnreachable
	}
	var out []source.Ref
	for _, e := range ents {
		if e.IsDir() || filepath.Ext(e.Name()) != ".log" {
			continue
		}
		out = append(out, source.Ref{Device: ref.Device, Access: source.AccessLocal, Path: filepath.Join(ref.Path, e.Name())})
	}
	return out, nil
}

func (s *Source) Open(_ context.Context, ref source.Ref, offset int64) (io.ReadCloser, error) {
	f, err := os.Open(ref.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, source.ErrNotFound
		}
		return nil, source.ErrUnreachable
	}
	if offset > 0 {
		if _, serr := f.Seek(offset, io.SeekStart); serr != nil {
			f.Close()
			return nil, source.ErrUnreachable
		}
	}
	return f, nil
}

func (s *Source) Close() error { return nil }

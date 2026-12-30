package k8s

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
)

// CopyFromPod copies a file or directory from a pod container to localPath using
// tar over the Kubernetes exec stream (matching kubectl cp).
func (c *Client) CopyFromPod(ctx context.Context, ns, pod, container, remotePath, localPath string) error {
	remotePath = strings.TrimSpace(remotePath)
	if remotePath == "" {
		return fmt.Errorf("remote path is required")
	}
	cleanRemote := path.Clean(remotePath)
	remoteDir := path.Dir(cleanRemote)
	remoteBase := path.Base(cleanRemote)
	if localPath == "" {
		localPath = remoteBase
	}
	localPath = expandHomePath(localPath)

	var stdout, stderr bytes.Buffer
	err := c.execNonTTY(ctx, ns, pod, container, []string{"tar", "cf", "-", "-C", remoteDir, remoteBase}, nil, &stdout, &stderr)
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("copy from pod: %s", msg)
		}
		return fmt.Errorf("copy from pod: %w", err)
	}
	return untarToLocal(&stdout, remoteBase, localPath)
}

// CopyToPod copies a local file or directory into remoteDir inside a pod
// container using tar over the Kubernetes exec stream (matching kubectl cp).
func (c *Client) CopyToPod(ctx context.Context, ns, pod, container, localPath, remoteDir string) error {
	localPath = expandHomePath(strings.TrimSpace(localPath))
	remoteDir = strings.TrimSpace(remoteDir)
	if localPath == "" || remoteDir == "" {
		return fmt.Errorf("both local path and remote destination are required")
	}
	var buf bytes.Buffer
	if err := tarFromLocal(localPath, &buf); err != nil {
		return err
	}
	var stderr bytes.Buffer
	err := c.execNonTTY(ctx, ns, pod, container, []string{"tar", "xf", "-", "-C", path.Clean(remoteDir)}, &buf, io.Discard, &stderr)
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("copy to pod: %s", msg)
		}
		return fmt.Errorf("copy to pod: %w", err)
	}
	return nil
}

func (c *Client) execNonTTY(ctx context.Context, ns, pod, container string, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
	req := c.clientset.CoreV1().RESTClient().
		Post().
		Resource("pods").
		Name(pod).
		Namespace(ns).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   command,
			Stdin:     stdin != nil,
			Stdout:    stdout != nil,
			Stderr:    stderr != nil,
			TTY:       false,
		}, scheme.ParameterCodec)

	cfg, err := c.streamingConfig(ctx)
	if err != nil {
		return err
	}
	u := req.URL()
	spdyExec, err := remotecommand.NewSPDYExecutor(cfg, "POST", u)
	if err != nil {
		return err
	}
	wsExec, err := remotecommand.NewWebSocketExecutor(cfg, "GET", u.String())
	if err != nil {
		return err
	}
	executor, err := remotecommand.NewFallbackExecutor(wsExec, spdyExec, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return err
	}
	return executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
		Tty:    false,
	})
}

func tarFromLocal(localPath string, w io.Writer) error {
	if _, err := os.Stat(localPath); err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	defer tw.Close()

	baseDir := filepath.Dir(localPath)
	return filepath.Walk(localPath, func(p string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !fi.Mode().IsRegular() && !fi.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(baseDir, p)
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
}

func untarToLocal(r io.Reader, remoteBase, localPath string) error {
	tr := tar.NewReader(r)
	absRoot, err := filepath.Abs(localPath)
	if err != nil {
		return err
	}
	destInfo, destErr := os.Stat(absRoot)
	destIsExistingDir := destErr == nil && destInfo.IsDir()

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		clean := filepath.Clean(hdr.Name)
		if filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
			return fmt.Errorf("unsafe tar entry %q", hdr.Name)
		}

		var target string
		if hdr.Typeflag == tar.TypeReg && clean == remoteBase && !destIsExistingDir {
			target = absRoot
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
		} else {
			base := absRoot
			rel := clean
			if !destIsExistingDir && strings.HasPrefix(rel, remoteBase+string(filepath.Separator)) {
				rel = strings.TrimPrefix(rel, remoteBase+string(filepath.Separator))
			} else if !destIsExistingDir && rel == remoteBase {
				rel = "."
			}
			target = filepath.Join(base, rel)
			// Guard against path traversal outside base.
			if target != base && !strings.HasPrefix(target, base+string(filepath.Separator)) {
				return fmt.Errorf("tar entry escapes destination: %q", hdr.Name)
			}
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode)&0o777|0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		}
	}
}

func expandHomePath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

package registry

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// nestedImageTarRe 匹配发布补丁包里的镜像归档：<pkg>/images/xxx.tar
var nestedImageTarRe = regexp.MustCompile(`(^|/)images/[^/]+\.tar$`)

// ImportImageHandler 上传 docker 镜像并推送到 Harbor 的指定 project。
// 支持两种输入：
//  1. docker save 导出的 .tar（根目录有 manifest.json）；
//  2. 发布补丁包 .tar.gz（里面 <pkg>/images/*.tar 才是镜像归档）。
func (r *Registry) ImportImageHandler(c *gin.Context) {
	project := strings.TrimSpace(c.PostForm("project"))
	if project == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "project is required"})
		return
	}
	// Harbor 项目只有一级（如 pess）；写成 pess/administration 会把后半段变成仓库名的一部分
	if strings.Contains(project, "/") {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "项目名只能是 Harbor 的一级项目（如 pess），不要带 /；想换仓库名请填「目标仓库名」",
		})
		return
	}
	// 可选：覆盖目标仓库名（默认用镜像自带的名称）
	targetRepo := strings.TrimSpace(c.PostForm("repo"))
	if strings.ContainsAny(targetRepo, "/:") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "目标仓库名不能包含 / 或 :"})
		return
	}
	file, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file is required"})
		return
	}
	f, err := file.Open()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	defer f.Close()

	tmp, err := os.CreateTemp("", "image-import-*.tar")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, f); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	tmp.Close()

	sources, err := collectImageTars(tmp.Name())
	for _, s := range sources {
		if s != tmp.Name() {
			defer os.Remove(s)
		}
	}
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	pushed := make([]string, 0, len(sources))
	repoNames := make([]string, 0, len(sources))
	for _, srcFile := range sources {
		out, err := exec.Command("docker", "load", "-i", srcFile).CombinedOutput()
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "docker load 失败: " + err.Error() + " / " + string(out)})
			return
		}
		src := parseLoadedImage(string(out))
		if src == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "未能从 .tar 解析镜像名，输出: " + string(out)})
			return
		}
		base := src
		if i := strings.LastIndex(src, "/"); i >= 0 {
			base = src[i+1:]
		}
		if targetRepo != "" {
			tag := ""
			if i := strings.LastIndex(base, ":"); i >= 0 {
				tag = base[i:]
			}
			base = targetRepo + tag
		}
		dst := "192.168.173.21/" + project + "/" + base
		if out, err := exec.Command("docker", "tag", src, dst).CombinedOutput(); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "docker tag 失败: " + err.Error() + " / " + string(out)})
			return
		}
		if out, err := exec.Command("docker", "push", dst).CombinedOutput(); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "docker push 失败: " + err.Error() + " / " + string(out)})
			return
		}
		pushed = append(pushed, dst)
		repoName := base
		if i := strings.LastIndex(repoName, ":"); i >= 0 {
			repoName = repoName[:i]
		}
		repoNames = append(repoNames, repoName)
	}

	resp := gin.H{"images": pushed}
	if len(pushed) == 1 {
		resp["image"] = pushed[0]
	}
	// 增量把新仓库合进缓存；拿不到缓存/查询失败时才整表失效（整表重拉很慢）
	updated := false
	if len(repoNames) > 0 {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
		for _, rn := range repoNames {
			updated = r.upsertRepoIntoCache(ctx, project, rn) || updated
		}
		cancel()
	}
	if !updated {
		r.invalidateCache()
	}
	c.JSON(http.StatusCreated, resp)
}

// collectImageTars 判断上传物是什么：
//   - 根目录有 manifest.json → 直接就是镜像 tar，返回它自己；
//   - 否则当作发布补丁包，把里面 images/*.tar 解出来返回。
func collectImageTars(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 1<<16)
	var reader io.Reader = br
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, gerr := gzip.NewReader(br)
		if gerr != nil {
			return nil, gerr
		}
		defer gz.Close()
		reader = gz
	}

	tr := tar.NewReader(reader)
	var extracted []string
	hasRootManifest := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			// 压缩包损坏/不是 tar：给出可读提示
			return nil, &importError{"上传的文件不是有效的 tar/tar.gz 归档: " + err.Error()}
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if name == "manifest.json" && hdr.Typeflag == tar.TypeReg {
			hasRootManifest = true
			continue
		}
		if !nestedImageTarRe.MatchString(name) || hdr.Typeflag != tar.TypeReg {
			continue
		}
		out, err := os.CreateTemp("", "image-nested-*.tar")
		if err != nil {
			return nil, err
		}
		n, cerr := io.Copy(out, tr)
		out.Close()
		if cerr != nil {
			os.Remove(out.Name())
			return nil, cerr
		}
		if n == 0 {
			os.Remove(out.Name())
			continue
		}
		extracted = append(extracted, out.Name())
	}

	if hasRootManifest {
		for _, e := range extracted {
			os.Remove(e)
		}
		return []string{path}, nil
	}
	if len(extracted) == 0 {
		return nil, &importError{"该文件既不是 docker save 产物（根目录没有 manifest.json），里面也没有 images/*.tar；请上传 docker save 导出的 .tar，或包含 images/*.tar 的发布补丁包"}
	}
	return extracted, nil
}

// importError 用于把业务提示原样返回给前端。
type importError struct{ msg string }

func (e *importError) Error() string { return e.msg }

// parseLoadedImage 从 docker load 输出解析 "Loaded image: <name:tag>"。
func parseLoadedImage(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "Loaded image: "); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

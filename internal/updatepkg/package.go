package updatepkg

import (
	"archive/zip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
)

const MaxPackage = 128 << 20
const MaxBinary = 96 << 20

var versionPattern = regexp.MustCompile(`^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)

type Manifest struct {
	Product string `json:"product"`
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	SHA256  string `json:"sha256"`
}

func AssetName(os, arch string) string { return "tunedav-" + os + "-" + arch + ".update.zip" }
func ValidVersion(version string) bool { return versionPattern.MatchString(version) }

func Newer(candidate, current string) bool {
	if !ValidVersion(candidate) || !ValidVersion(current) {
		return false
	}
	left, right := strings.Split(candidate[1:], "."), strings.Split(current[1:], ".")
	for i := range left {
		a, _ := strconv.Atoi(left[i])
		b, _ := strconv.Atoi(right[i])
		if a != b {
			return a > b
		}
	}
	return false
}

func Verify(reader io.ReaderAt, size int64, key ed25519.PublicKey, current, goos, arch, expected string, out io.Writer) (Manifest, error) {
	var manifest Manifest
	if size <= 0 || size > MaxPackage || len(key) != ed25519.PublicKeySize {
		return manifest, errors.New("更新包大小或公钥无效")
	}
	archive, err := zip.NewReader(reader, size)
	if err != nil || len(archive.File) != 3 {
		return manifest, errors.New("更新包格式无效")
	}
	entries := map[string]*zip.File{}
	for _, file := range archive.File {
		if entries[file.Name] != nil || !file.Mode().IsRegular() {
			return manifest, errors.New("更新包文件无效")
		}
		entries[file.Name] = file
	}
	read := func(name string, max uint64) ([]byte, error) {
		file := entries[name]
		if file == nil || file.UncompressedSize64 > max {
			return nil, errors.New("缺少有效的更新包描述或签名")
		}
		body, err := file.Open()
		if err != nil {
			return nil, err
		}
		defer body.Close()
		data, err := io.ReadAll(io.LimitReader(body, int64(max)+1))
		if uint64(len(data)) > max {
			return nil, errors.New("更新包描述过大")
		}
		return data, err
	}
	description, err := read("manifest.json", 4096)
	if err != nil {
		return manifest, err
	}
	signature, err := read("manifest.sig", ed25519.SignatureSize)
	if err != nil || !ed25519.Verify(key, description, signature) {
		return manifest, errors.New("更新包签名无效")
	}
	if json.Unmarshal(description, &manifest) != nil || manifest.Product != "TuneDav" || manifest.OS != goos || manifest.Arch != arch {
		return manifest, errors.New("更新包与当前平台不匹配")
	}
	if !Newer(manifest.Version, current) || expected != "" && manifest.Version != expected {
		return manifest, errors.New("更新包版本无效或不高于当前版本")
	}
	if digest, err := hex.DecodeString(manifest.SHA256); err != nil || len(digest) != sha256.Size {
		return manifest, errors.New("更新包摘要无效")
	}
	file := entries["tunedav"]
	if file == nil || file.UncompressedSize64 == 0 || file.UncompressedSize64 > MaxBinary {
		return manifest, errors.New("更新包缺少有效程序")
	}
	program, err := file.Open()
	if err != nil {
		return manifest, err
	}
	defer program.Close()
	hash := sha256.New()
	count, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(program, MaxBinary+1))
	if err != nil || count != int64(file.UncompressedSize64) || hex.EncodeToString(hash.Sum(nil)) != manifest.SHA256 {
		return manifest, errors.New("更新程序摘要不一致")
	}
	return manifest, nil
}

func Pack(out io.Writer, binary io.ReadSeeker, key ed25519.PrivateKey, version, goos, arch string) error {
	if !ValidVersion(version) || len(key) != ed25519.PrivateKeySize {
		return errors.New("版本或签名密钥无效")
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(binary, MaxBinary+1))
	if err != nil || n <= 0 || n > MaxBinary {
		return errors.New("程序文件大小无效")
	}
	if _, err = binary.Seek(0, io.SeekStart); err != nil {
		return err
	}
	manifest, _ := json.Marshal(Manifest{"TuneDav", version, goos, arch, hex.EncodeToString(hash.Sum(nil))})
	writer := zip.NewWriter(out)
	for _, entry := range []struct {
		name string
		body io.Reader
	}{
		{"manifest.json", strings.NewReader(string(manifest))},
		{"manifest.sig", strings.NewReader(string(ed25519.Sign(key, manifest)))},
		{"tunedav", binary},
	} {
		file, err := writer.Create(entry.name)
		if err != nil {
			return err
		}
		if _, err := io.Copy(file, entry.body); err != nil {
			return err
		}
	}
	return writer.Close()
}

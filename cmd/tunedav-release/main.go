package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"flag"
	"log"
	"os"
	"strings"

	"tunedav/internal/updatepkg"
)

func createFile(path string, mode os.FileMode) *os.File {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		log.Fatal(err)
	}
	return f
}

func writeKey(path string, data []byte, mode os.FileMode) {
	f := createFile(path, mode)
	if _, err := f.WriteString(base64.StdEncoding.EncodeToString(data) + "\n"); err != nil {
		f.Close()
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
}

func main() {
	keyName := flag.String("key", "", "Ed25519 签名私钥文件")
	generate := flag.Bool("generate-key", false, "生成私钥和对应的 .pub 文件")
	binary := flag.String("binary", "", "已构建的 TuneDav 程序")
	version := flag.String("version", "", "更新版本，例如 v0.1.1")
	arch := flag.String("arch", "arm64", "目标架构")
	flag.Parse()
	if *keyName == "" {
		flag.Usage()
		os.Exit(2)
	}
	if *generate {
		pub, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			log.Fatal(err)
		}
		writeKey(*keyName, private, 0o600)
		writeKey(*keyName+".pub", pub, 0o644)
		return
	}
	data, err := os.ReadFile(*keyName)
	if err != nil {
		log.Fatal(err)
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil {
		log.Fatal(err)
	}
	program, err := os.Open(*binary)
	if err != nil {
		log.Fatal(err)
	}
	defer program.Close()
	name := updatepkg.AssetName("linux", *arch)
	out := createFile(name, 0o644)
	err = updatepkg.Pack(out, program, key, *version, "linux", *arch)
	closeErr := out.Close()
	if err != nil || closeErr != nil {
		_ = os.Remove(name)
		log.Fatal("无法生成更新包：", err, closeErr)
	}
	log.Print(name)
}

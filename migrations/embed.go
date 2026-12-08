// Package migrations 把 SQL 迁移脚本编进二进制。
//
// 为什么用 go:embed 而不是运行时读文件：容器镜像里少挂一个目录就少一个
// 「启动时才发现文件不在」的故障点；而迁移脚本本来也不该在运行时被改。
package migrations

import _ "embed"

// Schema0001 是 v1.0.0 的初始 schema。
//
//go:embed 0001_init.sql
var Schema0001 string

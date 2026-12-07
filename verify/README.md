# 单文件受控移交（File Handover）验证

本目录包含“管理员把离职成员上传的**单个文件**移交给接手人”这一需求的实现验证脚本。
生产代码在仓库内（`/api/files/changeOwner` 端点及其领域服务 `internal/storage/Handover.go`），
本目录只放验证工具，不参与 `go build ./...`。

## 接口契约

`PUT /api/files/changeOwner`（API Key 需要 `EDIT` 权限；调用方必须是 Admin/SuperAdmin
等级，且拥有用户权限 `PERM_EDIT`（编辑他人上传））：

| 请求头 | 必填 | 说明 |
|---|---|---|
| `id` | 是 | 被移交文件的内部 ID；公开链接 `/d?id=<id>` 以此为准，**保持不变** |
| `newOwner` | 是 | 接手人用户 ID，必须是已存在且与当前所有者不同的用户 |
| `oldOwner` | 否 | 离职持有者的用户 ID；若提供，必须与文件记录中的 `UserId` 一致，否则 400。兼容别名 `currentOwner` / `fromOwner` / `oldUserId` / `currentUserId` |

成功返回更新后的 `FileApiOutput`（`UploaderId` 为新所有者）。只原子更新 `FileMetaData.UserId`
一列；`Id`、`PasswordHash`、`ExpireAt`/`UnlimitedTime`、`DownloadCount`/`DownloadsRemaining`、
`HotlinkId`、内容与加密信息均不改动，因此既有公开链接的密码、到期时间、下载次数与链接 URL 完全保持。

关键保证：

- **双方身份 + 管理员资格**：API Key 鉴权与 `ApiPermEdit` 作用域 → 路由 `AdminOnly` 等级校验 →
  用户级 `UserPermEditOtherUploads` 校验；服务层解析并校验旧/新两个用户，`oldOwner` 与记录做
  断言式比对。
- **移交后归属**：列表（全部/单条）、修改、删除的既有授权全部以 `file.UserId == user.Id`
  （或“他人上传”权限位）判定，移交后旧持有者的 Key 对该文件一律 401，新所有者可列表/修改/删除。
- **并发一致性**：移交在 `apimutex.TypeMetaData`（按文件 ID 分 stripe）临界区内完成
  “读校验 → 原子单列提交”，与下载计数临界区、元数据编辑互斥；数据库层用单条
  `UPDATE FileMetaData SET UserId=? WHERE Id=?`（Redis 为单字段 `HSET`）提交，并发下载/读取
  只能看到旧所有者或新所有者的完整记录，不会出现混合元数据。
- **失败不留半移交**：所有校验在写入前完成；提交是单条原子语句，任何失败都不会改动 `UserId`
  或其它字段。每次成功移交写审计日志 `LogChangeOwner`（旧/新/管理员 ID 与文件名）。

## 一键端到端核对（两用户 + 一条旧链接 + 并发请求）

```bash
./verify/run_handover_check.sh
```

脚本会：构建当前树的 Gokapi（缺失的 wasm embed 会先构建）→ 在临时目录生成独立
`config.json`/SQLite/数据目录 → 用 `--deployment-password` 非交互引导超级管理员 →
启动真实二进制 → 通过 HTTP 完成全部场景（41 项断言），结束后自动停止服务器并清理临时目录。
日志与结构化结果写入：

- `artifacts/handover-verification.log`（41/41 PASS 明细）
- `artifacts/handover-e2e-summary.json`（每条断言的机器可读结果）

场景覆盖：alice（旧持有者）上传 1 MiB 带密码、30 天有效、限 100 次下载的文件并拿到旧链接；
先用正确密码经旧链接下载 1 次（计数 0→1）；随后 **16 个并发旧链接下载与移交请求同时触发**，
另有 3 个元数据轮询线程；核对每个并发响应字节与原始载荷 SHA-256 一致、轮询到的
`UploaderId` 只可能是 alice/bob；移交后 alice 的 Key 对 list/modify/delete 均 401 且其列表
不含该文件，bob 的 Key 可 list/modify/delete；同一旧链接用同一密码仍下载到完全相同字节、
错误密码仍被拒绝；计数与真实下载次数严格一致（1+16+1=18，剩余 82）；最后 bob 删除成功、
文件 404。

也可以直接运行 Python 驱动（仅标准库）：

```bash
python3 -I verify/handover_e2e.py --binary /path/to/gokapi [--keep-workdir]
```

## Go 回归测试

```bash
go test -tags=test -count=1 -run TestUid61Handover -v ./internal/webserver/api/
go test -tags=test -race -count=1 -run TestUid61Handover ./internal/webserver/api/
go test -tags='test awsmock' -count=1 ./...
```

- `internal/webserver/api/uid61_handover_test.go`：HTTP 层完整契约（否定用例、失败后状态不变、
  归属切换、旧 Key 失效、新所有者权限、属性保持、删除）与并发下载/移交竞态（`-race` 干净）。
- 证据日志：`artifacts/handover-go-test.log`、`artifacts/handover-fulltest.log`（全量 46 个包通过）。

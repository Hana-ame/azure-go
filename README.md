# Moonchan Upload Server

Go 图片/文件上传服务，支持 R2 (Cloudflare)、本地文件系统及 p.sda1.dev (PSDA1) 后端。

> [!CAUTION]
> ### ⚠️ 绝对禁止上传任何非图片内容到 PSDA1 (p.sda1.dev)！
> - **PSDA1 存储后端仅限图片文件**（WebP / JPEG / PNG / GIF / BMP）。
> - **严禁**上传任何非图片文件（包括但不限于文档、文本、压缩包、音视频、脚本、可执行文件等）。
> - **严禁**通过伪造文件后缀名的方式绕过限制；服务端会对数据内容的前导魔数（Magic Bytes）进行严格字节级校验，非图片文件将直接被拦截拒绝并报错。

## 快速开始

```bash
# 构建
CGO_ENABLED=0 go build -o temp .

# 运行 (本地开发)
AZURE_DISABLE=true LISTEN_ADDR=0.0.0.0:8080 LOCAL_STORAGE_PATH=./data SALT=mysecret ./temp
```

## 配置

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `R2_ACCOUNT_ID` | Cloudflare R2 账户 ID | — |
| `R2_ACCESS_KEY_ID` | R2 Access Key | — |
| `R2_SECRET_ACCESS_KEY` | R2 Secret Key | — |
| `R2_BUCKET_NAME` | R2 存储桶名称 | — |
| `R2_PUBLIC_URL` | R2 公共访问 URL | — |
| `LOCAL_STORAGE_PATH` | 本地存储根目录 | `.` |
| `LOCAL_PUBLIC_URL` | 本地文件公开 URL 前缀 | 自动从请求 Host 推断 |
| `LISTEN_ADDR` | 监听地址 | `:8080` |
| `SDA1_S3_ADDR` | `p.sda1.dev` 图片专用独立监听地址（扁平 `/*path`，留空不启动） | 空（禁用） |
| `SDA1_S3_BUCKET` | 共享 `paths.db` 中使用的内部键前缀（URL 无需带 bucket） | `sda1` |
| `SDA1_S3_HASHES_DB` | 上传前 MD5 去重索引 SQLite 文件（路径映射复用 `paths.db`） | `sda1_hashes.db` |
| `SDA1_S3_AUTH_TOKEN` | `SDA1_S3_ADDR` Bearer Token（留空即无需 token） | 空（无鉴权） |
| `AZURE_S3_ADDR` | Azure 独立监听地址（扁平 `/*path`，留空不启动） | 空（禁用） |
| `AZURE_S3_BUCKET` | 共享 `paths.db` 中使用的 Azure 内部键前缀 | `mybucket` |
| `S3_AUTH_TOKEN` | `AZURE_S3_ADDR` Bearer Token（留空即无需 token） | 空（无鉴权） |
| `AZURE_DISABLE` | 禁用 Azure OneDrive (`true`) | — |
| `SALT` | 删除密钥盐值 | — |

配置写入 `.env` 文件自动加载，或通过环境变量传入。

## API

### 上传文件

```bash
# PUT raw body
curl -X PUT 'https://upload.moonchan.xyz/api/upload' \
  -H 'Content-Type: image/jpeg' \
  --data-binary @photo.jpg

# POST multipart (前端友好)
curl -X POST 'https://upload.moonchan.xyz/api/upload' \
  -F 'file=@photo.jpg'
```

### 本地存储

```bash
# 上传到本地文件系统 (非 R2)
curl -X PUT 'https://upload.moonchan.xyz/api/upload?dest=local' \
  -H 'Content-Type: image/jpeg' \
  --data-binary @photo.jpg

# 或通过前端网页
# http://localhost:8080/?dest=local
# localhost 自动使用本地存储 (无需 ?dest=local)
```

### 访问文件

```bash
# 本地存储文件
curl https://upload.moonchan.xyz/local/1700000000/abc123.jpg

# R2 文件
curl https://r2.moonchan.xyz/1700000000/abc123.jpg
```

### 删除文件

```bash
# 使用返回的 delete_url 即可
curl -X GET 'https://upload.moonchan.xyz/local/1700000000/abc123.jpg?delete=<hash>'
```

### S3 兼容 / 路径映射接口（独立地址，扁平 `/*path`）

主服务 `:8080` **不再挂载** `/:bucket/*key` 通配路由（避免任意 bucket 写入与 `/api/*`、`/r2/*` 等路由撞名）。所有对象读写均通过 `.env` 配置的独立监听地址提供，调用方直接用扁平路径 `PUT/GET/HEAD/DELETE /*path`，无需关心 bucket（未实现 SigV4 与 `ListObjects`）。详见 [S3_User_Guide.md](./S3_User_Guide.md)。

- **`p.sda1.dev` 图片专用服务（`SDA1_S3_ADDR`）**：例 `127.26.7.11:8080`（留空不启动），**默认无需 token**，不与 `S3_AUTH_TOKEN` 耦合；如需开启鉴权请设置 `SDA1_S3_AUTH_TOKEN`。
  - **只收图片**：按前 16 字节魔数校验（仅放行 `png / jpg / webp / gif / bmp`，伪造 `Content-Type` 的非图片或 `avif` 返回 `415 InvalidImageFormat`），上限 `5 MB`（超限返回 `413 EntityTooLarge`）。
  - **DB 路径映射与去重**：与 Azure **共享同一个 `paths.db`**（内部以 `SDA1_S3_BUCKET` 默认 `sda1` 作为键前缀隔离，URL 中不包含 bucket）。去重索引单独使用 `sda1_hashes.db`（存 `md5 -> p.sda1.dev 路径`，避免与 Azure `hashes.db` 的 `md5 -> 逻辑路径` 语义冲突），上传前命中直接返回 `x-amz-dedup-path`。
  - **逻辑删除**：`DELETE` 删除 `paths.db` 中对应映射（随后 `GET`/`HEAD` 返回 `404 NoSuchKey`）；`p.sda1.dev` 上游不支持物理删除。
- **Azure 服务（`AZURE_S3_ADDR`）**：例 `127.26.7.10:8080`（留空不启动），内部前缀为 `AZURE_S3_BUCKET`（默认 `mybucket`），可选 `S3_AUTH_TOKEN`。

```bash
# 1) 启动（监听地址由环境变量 / .env 指定，默认无需 token）
AZURE_DISABLE=true SDA1_S3_ADDR=127.26.7.11:8080 go run .

# 2) 扁平路径：上传 / 下载 / 元数据 / 逻辑删除（无需 bucket 段）
curl -i -X PUT http://127.26.7.11:8080/avatars/cat.png \
  -H "Content-Type: image/png" --data-binary @cat.png
curl http://127.26.7.11:8080/avatars/cat.png -o out.png
curl -I http://127.26.7.11:8080/avatars/cat.png
curl -i -X DELETE http://127.26.7.11:8080/avatars/cat.png

# 3) 查看共享的 SQLite 路径映射（内部键为 <prefix>/<path>）
sqlite3 paths.db "SELECT path, id FROM paths;"

# 4) 验证非图片拦截（预期 415 InvalidImageFormat）
curl -i -X PUT http://127.26.7.11:8080/fake.png \
  -H "Content-Type: image/png" --data-binary "not an image"

# 可选：开启 Bearer Token 鉴权后需带请求头
# SDA1_S3_ADDR=127.26.7.11:8080 SDA1_S3_AUTH_TOKEN=dev-tok AZURE_DISABLE=true go run .
# curl -H "Authorization: Bearer dev-tok" http://127.26.7.11:8080/avatars/cat.png
```

## 响应格式

```json
{
  "id": "<Azure OneDrive item ID; empty for non-Azure backends>",
  "path": "/<ts>/<filename>",
  "url": "https://<访问地址>/<path>",
  "delete_url": "https://<服务地址>/<backend>/<path>?delete=<hash>"
}
```

- `url`: 可直接访问的链接，图片浏览器内联显示
- `delete_url`: 访问即删除（需要 hash 验证）
- `id`: Azure 返回 OneDrive item ID；R2/Local 等非 Azure 后端为空字符串 (保留字段)

## upload.py

```bash
python upload.py photo.jpg           # 手动按任意键上传
python upload.py -a photo.jpg        # 自动上传，无需确认
```

## 架构

```
客户端 → nginx (443) → Go 服务 (8080)
                        ├── R2
                        ├── 本地文件系统 (?dest=local)
                        └── PSDA1 (p.sda1.dev，严格仅限图片)
         独立路径映射服务 (SDA1_S3_ADDR, 扁平 /*path, 默认无 token)
                        └── 魔数校验 (≤5MB) → paths.db (共享, 前缀 sda1) / sda1_hashes.db → p.sda1.dev
         独立 Azure 服务 (AZURE_S3_ADDR, 扁平 /*path, 可选 S3_AUTH_TOKEN)
                        └── paths.db (共享, 前缀 mybucket) / hashes.db → OneDrive
```

# S3 兼容层使用说明

**适用版本:** v26.07.10+

---

## 概述

`azure-go` 提供了兼容 Amazon S3 API 的存储接口，底层对接 Azure Drive。支持内容去重（相同内容只存一份）和路径映射（逻辑路径 $\to$ Azure 资源 ID，去重后路径不失效）。

---

## 一、连接方式

主服务（`:8080`）**已移除** `/:bucket/*key` 通配路由，避免任意 bucket 写入与已有代理路由撞名。对象读写统一通过由 `.env` / 环境变量配置的独立监听地址提供，调用方直接用扁平路径 `/*key`，无需关心 bucket（内部前缀仅用于隔离共享 `paths.db`）。

### 方式 A：Azure 独立地址（`AZURE_S3_ADDR`）

通过环境变量 `AZURE_S3_ADDR`（留空则不启动，例：`127.26.7.10:8080`）提供扁平路径接口，内部前缀为 `AZURE_S3_BUCKET`（默认 `mybucket`）：

```
PUT /path/to/file           上传（内部键 <prefix>/path/to/file）
GET /path/to/file           获取
HEAD /path/to/file          元数据
DELETE /path/to/file        删除
```

### 方式 B：p.sda1.dev 图片桶（`SDA1_S3_ADDR`，只收图片）

通过环境变量 `SDA1_S3_ADDR`（留空则不启动，例：`127.26.7.11:8080`）提供基于 `p.sda1.dev` 的图片桶，内部前缀为 `SDA1_S3_BUCKET`（默认 `sda1`）。监听器有两种模式，按是否设置了 `SDA1_S3_ACCESS_KEY` + `SDA1_S3_SECRET_KEY` 自动选择：

#### B1. chatto 兼容 S3 网关（v26.12.21+，`SDA1_S3_ACCESS_KEY` + `SDA1_S3_SECRET_KEY` 都非空时启用）

给 chatto（aws-sdk-go-v2，path-style `BaseEndpoint`）直接当 S3 用的桶：

- 路径带 bucket：`/{bucket}/{key}`；`bucket` 必须等于 `SDA1_S3_BUCKET`，否则返回 `404 NoSuchBucket`。
- 认证：**AWS SigV4**（`Authorization: AWS4-HMAC-SHA256 ...` 头，或 `X-Amz-*` 预签名查询串）；不接受匿名与 Bearer。区域取签名 credential scope 里的值（chatto 默认 `us-east-1`）。
- 接口：
  - `HEAD /{bucket}`（HeadBucket）、`PUT /{bucket}`（CreateBucket，幂等 200）、`GET /`（ListBuckets，只列该桶）
  - `GET /{bucket}?list-type=2`（ListObjectsV2：`prefix` / `delimiter` / `max-keys` / `continuation-token` / `start-after`，`NextContinuationToken` 分页）
  - `PUT /{bucket}/{key}`、`GET /{bucket}/{key}`、`HEAD /{bucket}/{key}`、`DELETE /{bucket}/{key}`（逻辑删除返回 204；`p.sda1.dev` 上游不支持物理删除）
  - `GET` 支持单段 `Range`（`bytes=A-B` / `bytes=A-` / `bytes=-N` → `206` + `Content-Range`，不可满足 → `416 InvalidRange`，多段/格式错按 S3 惯例忽略返回 `200` 全量）、`If-None-Match`（命中 `ETag` → `304`），以及预签名 URL 的 `response-cache-control` / `response-content-type` / `response-content-disposition` / `response-content-encoding` / `response-content-language` / `response-expires` 响应头覆盖。
- 错误为 S3 XML 格式（`NoSuchKey` / `NoSuchBucket` / `AccessDenied` / `EntityTooLarge` / `InvalidRange` …）；响应带 `ETag`（存储内容 MD5）、`Last-Modified`、`x-amz-meta-*`（PUT 时的 `x-amz-meta-*` 请求头原样回放）。
- **只收图片，统一存 WebP（图片以外一律禁止）**：按魔数放行 `png / jpeg / webp / gif / bmp / avif / heic`；`webp` 原样存，其余用 `ffmpeg`（`SDA1_S3_FFMPEG`，默认 `ffmpeg`）转成 WebP（`-c:v libwebp -q:v 85 -loop 0`，动图 GIF / 动画 WebP / AVIF 保留动画）。非图片（视频、音频、文本、SVG/PDF 等一切非图片）以及无法解码的图片返回 `403 AccessDenied`（code=`AccessDenied`，消息 `only image uploads are accepted`），不会触达上游；AVIF 会被转码，不会以 AVIF 落盘。
- 大小限制：请求体 ≤ 25 MiB（与 chatto 的 `core.assets.max_upload_size = '25MB'` 对齐），超限 `413 EntityTooLarge`；转码后的 WebP ≤ 5 MiB（`p.sda1.dev` 单文件上限）。首次转码（q=85）超过 5 MiB 时按 `85 → 75 → 65 → 55 → 45 → 35` 逐级降低 libwebp 质量重试，取第一个 ≤ 5 MiB 的结果；全部仍超限才返回 `413`。超过 5 MiB 的原生 WebP 也会重新编码压到限制内。
- 去重与映射：内容 MD5 去重走 `SDA1_S3_HASHES_DB`（默认 `sda1_hashes.db`）；对象大小 / Content-Type / ETag / Last-Modified / `x-amz-meta-*` 记录在 `SDA1_S3_META_DB`（默认 `sda1_meta.db`），供 ListObjectsV2 与 GET/HEAD 使用；路径映射仍写共享 `paths.db`（键为 `<bucket>/<key>`，与旧 s3-proxy 的物理键一致）。上传给 `p.sda1.dev` 的文件名以 `.webp` 结尾，保证回源 `Content-Type: image/webp`。

#### B2. 旧扁平模式（未设置 `SDA1_S3_ACCESS_KEY` / `SDA1_S3_SECRET_KEY`）

- 扁平路径 `/*key`，可选 Bearer 鉴权 `SDA1_S3_AUTH_TOKEN`（留空即匿名）。
- 仅放行魔数为 `png / jpg / webp / gif / bmp` 且 `≤ 5 MB` 的图片（非图片返回 `415 InvalidImageFormat`，超限返回 `413 EntityTooLarge`），内容不转码。
- 与 Azure S3 **共享同一个 `paths.db`** 保存路径映射（内部键为 `<prefix>/<path>`）；去重索引单独使用 `SDA1_S3_HASHES_DB`（默认 `sda1_hashes.db`，因与 Azure `hashes.db` 存的值语义不同）。
- `DELETE` 为逻辑删除（删 `paths.db` 映射，随后 `GET`/`HEAD` 返回 `404 NoSuchKey`）；`p.sda1.dev` 上游不支持物理删除。

```bash
# B2：默认无 token 直传（无需 bucket 段）
curl -X PUT http://127.26.7.11:8080/avatars/cat.png \
  -H "Content-Type: image/png" \
  --data-binary @cat.png

# B1：chatto 侧配置（aws-sdk-go-v2）
#   endpoint = http://127.26.7.11:8080   bucket = chatto   region = us-east-1
#   access_key / secret_key = SDA1_S3_ACCESS_KEY / SDA1_S3_SECRET_KEY
#   UsePathStyle = true
```

---

## 二、认证

单 Bucket 服务器支持 **Bearer Token 鉴权**。

设置环境变量 `S3_AUTH_TOKEN` 后，所有请求必须带 token：

```bash
# 设置 token
export S3_AUTH_TOKEN="your-secret-token"

# 请求时必须带
curl -H "Authorization: Bearer your-secret-token" http://127.26.7.10:8080/myfile.txt
```

如果 `S3_AUTH_TOKEN` 为空，则**关闭鉴权**，任何客户端均可访问。

---

## 三、使用示例（curl）

### 上传文件

```bash
# 多 bucket 模式：上传到 bucket "images"，key 为 "photo.jpg"
curl -X PUT http://host:8080/images/photo.jpg \
  -H "Content-Type: image/jpeg" \
  --data-binary @photo.jpg

# 单 bucket 模式：直接上传到 mybucket
curl -X PUT http://127.26.7.10:8080/photo.jpg \
  -H "Content-Type: image/jpeg" \
  --data-binary @photo.jpg
```

响应头包含 `ETag`（内容 MD5）和 `x-amz-request-id`。
如果触发了去重，会额外返回 `x-amz-dedup-path`。

### 下载文件

```bash
# 方式 A：指定 bucket
curl http://host:8080/images/photo.jpg -o photo.jpg

# 方式 B：单 bucket（路径即为 key）
curl http://127.26.7.10:8080/photo.jpg -o photo.jpg
```

### 获取元数据

```bash
curl -I http://host:8080/images/photo.jpg
# Content-Length: 12345
# Content-Type: image/jpeg
```

### 删除文件

```bash
curl -X DELETE http://host:8080/images/photo.jpg
```

成功返回 `204 No Content`。

---

## 四、关键特性（透明自动运行）

以下特性无需用户配置，系统自动处理：

### 1. 内容去重（Deduplication）
同一份内容上传多次，Azure 上**只存一份**。
```bash
# 上传两次相同内容到不同路径
echo "hello" | curl -X PUT --data-binary @- http://host:8080/bucket/a.txt
echo "hello" | curl -X PUT --data-binary @- http://host:8080/bucket/b.txt
# b.txt 不会被真正存储，而是指向 a.txt 的物理文件。
# 两个路径都可以正常下载，互不影响。
```

### 2. 路径映射（Path-to-ID）
系统在本地 `paths.db` 中维护 S3 路径 $\to$ Azure 资源 ID 的映射。即使底层文件因去重被移动或删除，访问路径仍然有效。**该过程完全无感。**

- 上传时自动记录映射。
- 下载/删除时优先使用 Azure 资源 ID 直接操作，速度更快。

### 3. Token 自动刷新
系统后台每 20 分钟自动刷新 Azure Access Token。无需人工干预。

---

## 五、配置说明

### 环境变量

| 变量 | 作用 | 默认值 |
| :--- | :--- | :--- |
| `LISTEN_ADDR` | 主服务监听地址 | `:8080` |
| `S3_AUTH_TOKEN` | 单 Bucket 服务器 Bearer Token | 空（无认证） |
| `SDA1_S3_ADDR` | 方式 B 监听地址 | 空（不启动） |
| `SDA1_S3_BUCKET` | 方式 B 桶名 / 内部前缀 | `sda1` |
| `SDA1_S3_ACCESS_KEY` / `SDA1_S3_SECRET_KEY` | 设置后方式 B 启用 chatto 兼容 S3 网关（SigV4） | 空（旧扁平模式） |
| `SDA1_S3_AUTH_TOKEN` | 方式 B2 扁平模式 Bearer Token | 空（无认证） |
| `SDA1_S3_HASHES_DB` | 方式 B 去重索引 | `sda1_hashes.db` |
| `SDA1_S3_META_DB` | 方式 B1 对象元数据（ListObjectsV2 / ETag / Last-Modified） | `sda1_meta.db` |
| `SDA1_S3_FFMPEG` | 方式 B1 转 WebP 用的 ffmpeg | `ffmpeg` |
| `tenent_id` | Azure 租户 ID | 必填 |
| `client_id` | Azure 应用 ID | 必填 |
| `client_secret` | Azure 应用密钥 | 必填 |
| `SCOPE` | OAuth 作用域 | 必填 |

### 本地数据文件

| 文件 | 用途 | 说明 |
| :--- | :--- | :--- |
| `hashes.db` | 内容去重索引（MD5 $\to$ 路径） | 自动创建，保留历史 |
| `paths.db` | 路径 $\to$ 资源 ID 映射 | 自动创建，保留历史 |
| `refresh_token` | 持久化的 Refresh Token | 自动更新 |

---

## 六、日志与调试

启动日志中包含诊断信息：

```
[Init] Version: v26.07.10
[Init] Current Working Directory: /home/user/azure
[Init] Successfully loaded from file: refresh_token
[Token Loaded] access_token:
<token value>
[Init] Agent Config: tenent_id=xxx, client_id=xxx, scope=xxx
[Token Renewed] access_token:
OLD: <old token>
NEW: <new token>
```

### 排查环境问题（Crontab 场景）
如果自动启动失败但手动启动正常，查看 `nohup.out` 中的：
1. **`Current Working Directory`** — 是否在正确的目录
2. **`Successfully loaded from file`** — `refresh_token` 和 `access` 文件是否被正确加载
3. **`Token Loaded`** — Token 值是否为空

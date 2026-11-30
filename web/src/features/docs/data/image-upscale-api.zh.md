# 图片超分 API

每次提交一张原图，选择模型和倍率。接口返回任务 ID，使用同一平台 API Key 查询，成功后下载一张成品。控制台「图片工作台 → 图片超分」和 API 均支持 **1.0–4.0 倍，步长 0.1**。

## 接口与模型

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| POST | `/v1/images/upscales_async` | 提交超分任务 |
| GET | `/v1/images/upscales_async/{task_id}` | 查询进度、失败原因和成品地址 |

提交与查询均使用 `Authorization: Bearer $NEW_API_KEY`。将示例中的 `NEW_API_BASE` 设置为站点地址，例如 `https://api.example.com`，末尾省略 `/v1`。提交后保存 `task_id` 和 `query_url`。直接使用 `query_url` 或按上表拼接查询路径。

| 模型 | 用途 |
| --- | --- |
| `upscale-lanczos` | 基础放大，适合文字、图表和清晰素材 |
| `upscale-span-48` | 细节增强，适合插画、商品图和纹理丰富的素材 |
| `upscale-realesrgan` | 去噪增强，适合有噪点和压缩痕迹的素材 |

倍率分别应用于原图的宽和高，两项各自四舍五入。1000×800 的原图以 1.4 倍提交时，输出 1400×1120。1 倍保持原尺寸，细节增强和去噪模型仍执行相应处理。

## 提交参数与原图限制

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `model` | 字符串，必填 | 当前 API Key 有权使用的超分模型 ID |
| `image` | 字符串或文件，必填 | JSON 传一个公网 HTTPS 直链，最长 8192 字节。multipart 上传一个图片文件 |
| `scale` | 数字，必填 | 1.0–4.0，步长 0.1，无默认值。JSON 传普通十进制数字，如 `1.4`。multipart 传表单值 `1.4` |
| `output_format` | 字符串，可选 | `png` 或 `jpeg`，默认 `png`。如需保留透明度，请使用 PNG |
| `Idempotency-Key` | HTTP 请求头，建议填写 | 最长 255 个 UTF-8 字节。每次独立操作使用不同的键 |

- 原图格式支持 PNG、JPEG 和静态 WebP。每次只提交一张图。公网 URL 必须可直接访问，无需登录、Cookie 或额外请求头。网关受理时校验 URL 格式，异步任务首次按直链提交。收到 HTTP 202 后继续查询，原图读取和处理结果在同一任务中返回。
- 原图和成品的最长边上限为 16,384 像素，总像素上限为 134,400,000。细节增强和去噪模型的**原图**还受最长边 4,096 像素和总像素 8,400,000 限制。上传文件或回退为文件时，平台校验原图并计算目标尺寸。直链提交时，上游读取原图并检查尺寸，平台保存成品时再检查图片格式与尺寸上限。实际交付尺寸见查询结果的 `width`、`height`。
- 文件大小上限为 64 MiB，实际取平台配置、渠道限制和接口限制中较小的值。平台默认单张原图和成品下载上限为 32 MiB。实际字节限制取适用配置中较严格的值。反向代理也可能设有上传限制。大图若超限，请缩小原图或降低倍率。

### 公网 URL

```bash
curl --fail-with-body "$NEW_API_BASE/v1/images/upscales_async" \
  -H "Authorization: Bearer $NEW_API_KEY" \
  -H 'Idempotency-Key: upscale-url-001' \
  -H 'Content-Type: application/json' \
  -d '{"model":"upscale-lanczos","image":"https://example.com/input.jpg","scale":1.4}'
```

### 上传文件

```bash
curl --fail-with-body "$NEW_API_BASE/v1/images/upscales_async" \
  -H "Authorization: Bearer $NEW_API_KEY" \
  -H 'Idempotency-Key: upscale-file-001' \
  -F 'model=upscale-span-48' \
  -F 'image=@input.png' \
  -F 'scale=2.6'
```

提交成功返回 HTTP 202。`Location` 与响应中的 `query_url` 指向同一任务，`Retry-After` 给出建议等待秒数。

远端在创建任务前明确拒绝原图，或已知远端任务确认因原图下载失败而结束且未扣费时，平台会尝试安全下载并校验原图。遇到临时网络故障、HTTP 429 或 5xx 时，平台最多尝试下载三次，含首次下载。链接无效、访问被拒绝或图片校验失败时结束回退。校验通过后，平台以文件继续处理同一任务，沿用原任务 ID 和原预扣。提交超时或网络中断时，系统先核对原操作。

```json
{
  "task_id": "asyncimg_example",
  "query_url": "https://api.example.com/v1/images/upscales_async/asyncimg_example"
}
```

## 查询进度与下载

```bash
curl --fail-with-body "$NEW_API_BASE/v1/images/upscales_async/$TASK_ID" \
  -H "Authorization: Bearer $NEW_API_KEY"
```

| `status` | 客户端操作 |
| --- | --- |
| `queued`、`processing` | 按 `Retry-After` 间隔继续查询。缺少该响应头时可间隔 3–5 秒 |
| `succeeded`，且 `result_expired` 为 `false` | 下载 `data[0].url`，使用 `width`、`height` 读取实际成品尺寸 |
| `succeeded`，且 `result_expired` 为 `true` | 结果已过期或已清理，`data` 为空 |
| `failed` | 查看 `error_code`、`fail_reason` 和 `billing_status`。存储、结算或执行结果待核对时，联系管理员并提供原任务 ID |

响应另有 `scale`（实际请求倍率）、`progress`（任务进度）和 `stage`（处理阶段）。`stage` 常见值为 `queued`、`generating`、`saving`、`completed` 和 `failed`。若 `status=failed` 同时 `stage=saving`，管理员仍可检查原任务的存储或结算状态。账务处理中请以 `billing_status` 和任务详情为准，`refunded` 表示预扣已经释放。

成品地址由平台存储配置决定。下载时保留完整 URL 及其查询参数。建议下载后自行保留需要长期使用的成品。查询 HTTP 200 表示查询成功，任务结果由响应中的 `status` 确定。

```json
{
  "task_id": "asyncimg_example",
  "status": "succeeded",
  "stage": "completed",
  "scale": 1.4,
  "billing_status": "succeeded",
  "result_expired": false,
  "data": [{"url": "https://api.example.com/v1/media/files/img_0123456789abcdef0123456789abcdef.png", "width": 1400, "height": 1120}]
}
```

## 失败后的处理

| 场景 | 客户端操作 |
| --- | --- |
| 提交返回 `400 invalid_request`，提示链接无效 | 检查链接是否为公网 HTTPS 直链。修改原图后使用新幂等键 |
| 提交返回 `400 invalid_image`，提示上传文件无效 | 核对上传文件的格式、大小和尺寸。修正文件后使用新幂等键 |
| 提交超时或连接中断，手里没有任务 ID | 用原 API Key、原幂等键和相同的模型、原图、倍率、输出格式重试。回复中的 `X-Idempotency-Replayed: true` 表示返回了原任务 |
| 已取得任务 ID，查询暂时失败 | 继续查询原任务。按 `Retry-After` 或退避间隔重试 |
| 查询显示原图读取最终失败 | 检查原图直链是否仍可访问，或使用 multipart 上传原文件。新提交使用新幂等键，原任务费用状态见 `billing_status` |
| 同一 Key 下使用原幂等键提交不同内容 | HTTP 409。恢复原提交时保持参数与素材一致。新的操作使用新的幂等键 |
| 成品下载失败、存储或结算待恢复 | 保留原任务 ID。平台会重试适用的临时故障，管理员可检查并恢复原任务。上游结果链接已过期时，由管理员核对原任务和费用后处理 |

| HTTP 状态 | 处理方式 |
| --- | --- |
| 400 | 检查 `error.code` 和 `error.message`，核对倍率、原图、格式和价格配置 |
| 401 | 检查 API Key 是否有效 |
| 403 | 检查模型权限、分组、额度是否足够。站点配置未就绪时联系管理员 |
| 404 | 核对任务 ID、查询端点及提交时使用的 API Key |
| 409 | 核对幂等键对应的原请求 |
| 413 | 请求体超过限制。缩小或压缩原图 |
| 429、503 | 有 `Retry-After` 时按其指定时间等待。提交仍使用原幂等键，查询仍使用原任务 ID |

## 计费

每个模型可配置按倍率档或成品像素档计费。按倍率档时，将请求倍率向上匹配 1×、2×、3×、4× 四档。按成品像素档时，使用平台验证的成品宽 × 高，依次匹配不超过 4,200,000、16,800,000、67,200,000 或 134,400,000 像素的档位。

例如将 1000 × 800 的原图放大 1.4 倍，成品为 1400 × 1120。倍率计费匹配 2× 档，成品像素计费使用 1,568,000 像素，匹配第一档。

平台在任务受理时锁定价格和分组倍率，向上游发送前预扣。按成品像素档计费时，上传文件按校验后的原图尺寸和倍率估算成品像素并预扣。提交直链且成品尺寸未知时，预扣按该模型四档中最高的配置价计算。成功交付后按适用档位结算并调整差额，确认失败后释放预扣。执行结果或账务待确认时，预扣可能保留至核对完成。查询和下载原任务结果无需再次提交。

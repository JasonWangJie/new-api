# new-api 异步图片、视频与音频 API 接口文档

更新：2026-12-13。源码仓库：[JasonWangJie/new-api](https://github.com/JasonWangJie/new-api)。本文依据当前工作区实现整理统一调用契约；new-api / QuantumNous 项目信息保留。

本文按调用场景介绍异步图片、视频与音频接口。调用方选择已开通、支持目标操作的模型，由服务自动选路。素材类型、尺寸、时长及扩展参数以各模型的说明为准。

图片超分使用独立接口。提交、查询和计费示例见[第 4.5 节](#45-图片超分)。[图片超分 API 专页](web/src/features/docs/data/image-upscale-api.zh.md)

## 图片存储与清理

存储通道由站点管理员选择，调用方无需传递存储供应商或桶名。本地图片返回本站文件地址；R2 等对象存储配置公开访问地址后，普通图片结果直接返回无签名的对象存储地址，API 查询与任务详情使用相同规则。切换通道不会搬迁已有图片，历史图片仍按原存储位置访问；上传排队不会重新生成或重复计费。站点可按小时或天设置定时物理清理，达到清理年龄的已完成图片结果可在任务或结果保留期结束前被删除；进行中的任务以及有效图库、广场、输入素材或上传引用继续受保护。新建手动预览选择存储通道及图片年龄后，也按图片年龄清理，可忽略对象和已结束任务的保留期；预览固定通道历史版本、截止时间及对象范围，确认执行沿用同一规则。旧手动预览和已确认作业、缺少通道或年龄的旧兼容请求维持原保留期规则，需重新预览才能使用新规则。手动表单默认图片年龄仍为 180 天，可由管理员调整。清理不改变任务成功状态、任务记录保留期或原计费。无签名直链没有签名到期时间，图片保留期仍适用；请及时保存需要长期留存的产物。

## 1. 先选对接口

| 场景 | 方法与路径 | 请求格式 |
| --- | --- | --- |
| 文生图；带参考图生成 | `POST /v1/images/generations_async` | JSON 或 multipart |
| 图生图／图片编辑 | `POST /v1/images/edits_async` | JSON 或 multipart，至少一张参考图 |
| 图片超分 | `POST /v1/images/upscales_async` | JSON 公网 HTTPS 直链，或 multipart 单文件 |
| 查询图片超分任务 | `GET /v1/images/upscales_async/{task_id}` | 无请求体 |
| 文生视频、参考素材生视频、首尾帧生成 | `POST /v1/videos/generations_async` | JSON；所选模型支持时也可用 multipart |
| 视频编辑 | `POST /v1/videos/edits_async` | JSON |
| 视频延长 | `POST /v1/videos/extensions_async` | JSON |
| 查询普通异步图片或视频任务 | `GET /v1/media/tasks_async/{task_id}` | 无请求体 |
| 生成音频或为视频配音 | `POST /v1/audio/generations` | JSON，必填 `Idempotency-Key` |
| 查询异步音频任务 | `GET /v1/audio/generations/{id}` | 无请求体 |
| 旧版视频对象读取 | `GET` / `HEAD /v1/media/objects/{object_id}` | 保留既有签名 URL 访问协议 |
| 读取按文件名提供的已保存产物 | `GET` / `HEAD /v1/media/files/{filename}` | 使用服务返回的完整结果 URL |

图片与视频异步提交成功受理后返回 **HTTP 202** 与 `task_id`、`query_url`。客户端使用提交时的同一个 Key 查询返回的 `query_url`，直到任务完成。图片超分的 `query_url` 使用专用路径。音频提交返回 **HTTP 202** 与 `id`，查询与下载见[第 11 节](#11-异步音频)。

标准同步图片接口在同一次响应中返回 `data`，其中的 URL 产物也遵循执行渠道的交付设置。本文的任务查询适用于异步入口。不带 `_async` 的视频接口遵循各自的协议。 [兼容入口](#9-旧版兼容入口)

## 2. 调用约定与任务流程

示例使用 Bash 与 curl。`BASE_URL` 是服务根地址，不带 `/v1` 或末尾斜杠；`API_KEY` 是本站 API Key。Windows PowerShell 可使用 `curl.exe`，把 JSON 保存为 UTF-8 文件后用 `--data-binary '@request.json'` 提交。

```bash
export BASE_URL='https://api.your-domain.com'
export API_KEY='替换为本站 API Key'
```

示例中的 `YOUR_IMAGE_MODEL`、`YOUR_VIDEO_MODEL` 等是**待替换的模型名占位符**，不是实际型号。请替换为已开通且支持示例操作、素材与参数的模型。素材地址也必须替换为有效地址。

| 请求头 | 说明 |
| --- | --- |
| `Authorization: Bearer <API_KEY>` | 提交和任务查询必需。图片与视频查询使用提交时的同一个 Key，音频查询须属于任务创建账户 |
| `Content-Type: application/json` | JSON 提交使用 |
| `Content-Type: multipart/form-data` | 文件提交使用；curl `-F` 会生成 boundary，不手填此头 |
| `Idempotency-Key` | 图片与视频可选，最多 255 个 UTF-8 字节。音频必填，需 1–128 个 UTF-8 字节 |

**图片任务受理回包示例**

```http
HTTP/1.1 202 Accepted
Location: https://api.your-domain.com/v1/media/tasks_async/asyncimg_example
Retry-After: 3
Cache-Control: no-store
Content-Type: application/json

{"task_id":"asyncimg_example","query_url":"https://api.your-domain.com/v1/media/tasks_async/asyncimg_example"}
```

保存实际返回的任务号，优先请求 `query_url`；若返回相对路径，将其拼接到本站根地址。

```bash
curl -sS "$BASE_URL/v1/media/tasks_async/asyncimg_example" \
  -H "Authorization: Bearer $API_KEY"
```

建议按 `Retry-After`，或间隔至少 3 秒查询；网络错误或 5xx 时逐步延长间隔。HTTP 查询失败不等于任务失败。查询返回 `stage=completed`、`status=succeeded` 且 `data` 非空时读取结果，其他状态见[第 6 节](#6-统一任务查询与结果)。

客户端断开连接不会取消已受理任务。图片与视频使用提交时的 API Key 查询，换用同一账户的其他 Key 通常会得到 404。账户、Key、IP、分组与模型权限继续由服务端检查。音频的受理与查询示例见[第 11 节](#11-异步音频)。

## 3. 幂等重试

一个新的业务操作使用一个新的 `Idempotency-Key`；同一操作超时重试时，保留原 Key 和请求内容。同一 Key 的有效重放返回原任务，并带 `X-Idempotency-Replayed: true`；同一 Key 对应不同请求返回 409。

| 请求类型 | 判定相同请求的依据 |
| --- | --- |
| 普通图片 JSON | 同一提交路径和完全相同的原始请求字节。空白或字段顺序变化也可能冲突 |
| 普通图片 multipart | 同一提交路径和完全相同的原始请求字节。重新执行 `curl -F` 可能因 boundary 变化而冲突 |
| 图片超分 JSON 或 multipart | 同一提交格式、模型、原图 URL 或文件内容、倍率及输出格式 |
| 视频 JSON | 同一提交路径与原始请求字节 |
| 视频 multipart 生成 | 规范化 part 摘要；仅 boundary 变化不创建新任务，字段顺序、part 头、文件名、MIME 或内容变化可能冲突 |
| 音频 JSON | 完全相同的原始请求字节，空白或字段顺序变化也可能冲突 |

幂等身份绑定当前 API Key。生成、编辑、延长是不同操作，不跨路径复用同一个 Key。已拿到 `task_id` 后继续查询原任务，不通过新 Key 重提来解决下载、保存或结算问题。

如果站点按策略重试已确认的图片生成失败，同一任务可能继续排队或生成。请继续查询原 `query_url`，等待任务结束。

内部状态或失败原因中的 `execution_unknown` 表示无法确认上游是否已经执行；公共查询可能将它投影为 `status=failed`。请保留原任务号并联系技术支持；重新提交可能造成重复生成或费用。

## 4. 异步图片

### 4.1 参数与参考图

`generations_async` 没有参考图时执行文生图；带有效参考图时，模型须支持参考图生成或编辑。`edits_async` 明确要求至少一张有效参考图；只传提示词或 mask 不成立。

| 字段 | 类型 | 必需／默认 | 说明 |
| --- | --- | --- | --- |
| `model` | string | 必需 | 已开通且支持本次操作的模型名 |
| `prompt` | string | 必需 | 去除首尾空白后非空，最多 64 KiB |
| `n` | integer | 默认 1 | 1–128，模型可设更小的上限。8K 等扩展档位每次提交一张 |
| `size` | string | 可选 | 如 `1024x1024`、`auto`，须符合模型能力 |
| `resolution` | string | 可选 | `1K`、`2K`、`4K`、`AUTO`；明确支持的模型可用 `0.5K`，以当前模型和操作实际开通的规格为准。部分模型可用 8K 等扩展档位 |
| `aspect_ratio` | string | 可选 | `auto` 或模型支持的比例，如 `1:1`、`16:9` |
| `quality`、`background` | string | 可选 | 使用所选模型支持的值 |
| `output_format` | string | 可选 | 格式能力依模型；OpenAI 2.6 图片格式扩展见第 4.3 节 |
| `frame_count` | integer | 可选 | GIF 帧数；适用模型、默认值与边界见第 4.3 节 |
| `frame_duration_ms` | integer | 可选 | GIF 单帧间隔毫秒数；适用范围见第 4.3 节 |
| `response_format` | string | 可选 | 上游输出形式提示；公共任务结果仍通过 URL 提供 |
| `image` | string / string[] | 有参考图时使用 | JSON 图片 URL 或完整 Data URI |
| `image_urls` | string[] | 有参考图时使用 | JSON 图片 URL 或完整 Data URI 数组 |
| `images` | object[] | 有参考图时使用 | 如 `[{"image_url":"https://..."}]`；不支持 `file_id` |
| `mask` | string / object | 可选 | URL 或 `{"image_url":"..."}`，须同时提供参考图且模型支持蒙版 |

参考图采用一种支持的字段写法，避免重复传入同一图片。JSON 中的裸 Base64、本机路径和 `@file.png` 不会上传文件；使用完整 Data URI 或可访问的 URL。multipart 上传使用 `image`／`image[]` 文件 part，可重复添加，并可按模型能力附加 `mask` 文件。图片按实际格式与解码结果校验，不仅检查扩展名。

同时填写 `size`、`resolution`、`aspect_ratio` 时应彼此一致。原生像素尺寸用于分辨率路由，具体生成尺寸还由模型与执行协议决定；参数不能强迫模型输出其不支持的尺寸。显式 0 或 false 不代表省略，`n=0` 等非法值在受理前拒绝。模型特有的数量别名也受数量边界与冲突检查。

使用 OpenAI 官方图像接口时，服务将请求的尺寸规格转换为 `size`，实际可用的像素尺寸取决于所选模型。

以已开通 8K 文生图的 `gemini-nano-banana-3` 为例，可在文生图请求中使用 `"resolution":"8K"`、`"aspect_ratio":"1:1"` 和 `"n":1`。Gemini 兼容异步入口使用 `extra_body.google.image_config.image_size` 指定 `8K`。模型或本次文生图、参考图编辑未开通所选档位时，请求返回 HTTP 400。扩展档位成品默认单张下载上限为 200 MiB（209,715,200 字节），实际限制以站点及渠道的配置为准。

### 4.2 两个调用场景

**文生图：**替换 `YOUR_IMAGE_MODEL`。不需要参考图；其他可选参数可按模型能力添加。

```bash
curl -i -sS "$BASE_URL/v1/images/generations_async" \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: image-text-001' \
  --data-binary '{
    "model": "YOUR_IMAGE_MODEL",
    "prompt": "清晨自然光下的陶瓷花瓶，简洁构图",
    "n": 1,
    "size": "1024x1024"
  }'
```

**图生图／图片编辑：**替换 `YOUR_IMAGE_EDIT_MODEL` 为支持参考图的模型，并替换素材 URL。此例使用 JSON 单张参考图 URL。

```bash
curl -i -sS "$BASE_URL/v1/images/edits_async" \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: image-edit-001' \
  --data-binary '{
    "model": "YOUR_IMAGE_EDIT_MODEL",
    "prompt": "保留主体轮廓，将背景改为明亮摄影棚",
    "n": 1,
    "image": "https://cdn.example/source.png"
  }'
```

上传本机参考图时，使用同一编辑路径，去掉 JSON 请求头与 `--data-binary`，改用 `-F 'model=YOUR_IMAGE_EDIT_MODEL'`、`-F 'prompt=保留主体并修改背景'`、`-F 'image=@/实际路径/reference.png;type=image/png'`。生成路径也接受相同参考图形式，但同样要求模型支持。

### 4.3 GIF、SVG 与帧参数

本次新增的 GIF、SVG 输出和 `frame_count`、`frame_duration_ms` **仅适用于 OpenAI 2.6+ 生图系列**；当前实现明确支持的型号是 `gpt-image-2.6-flare`、`gpt-image-2.6-sunburst`。其他型号是否支持要按实际适配与模型能力确认，不能仅凭版本号或类似名称推断。

| 参数 | 类型 | 非必填时默认 | 允许值／范围 |
| --- | --- | --- | --- |
| `output_format` | string | `png` | `png`、`webp`、`jpeg`、`gif`、`svg`，使用小写 |
| `frame_count` | integer | GIF 为 `9` | 2–16，仅 `output_format=gif` 时可填写 |
| `frame_duration_ms` | integer | GIF 为 `200` | 20–2000 毫秒，仅 `output_format=gif` 时可填写 |

在上面两个图片场景中，将模型替换为已开通的适用型号，并在同一请求添加以下 GIF 参数片段即可；无需更换提交或查询接口：

```json
{
  "output_format": "gif",
  "frame_count": 15,
  "frame_duration_ms": 100
}
```

输出 SVG 时只添加 `"output_format": "svg"`；PNG、WebP、JPEG 同理，均不填写帧参数。GIF 的两项帧参数可分别省略，由服务补齐 9 和 200。multipart 使用 `-F 'output_format=gif'`、`-F 'frame_count=15'`、`-F 'frame_duration_ms=100'`。

JSON 帧参数必须是整数，不能是数字字符串、`null` 或小数。类型错误、超界、非法格式、非 GIF 携带帧参数均返回 400；显式 0 不使用默认值。`n` 是产物数量，`frame_count` 是单个 GIF 的帧数。

服务校验并转发请求值；实际帧数和间隔由上游生成结果决定，现有实际调用已出现与请求不一致的情况，因此不能把参数受理成功视为精确帧控制保证。GIF 保存保留动画，仍受总像素与文件大小限制；SVG 须通过静态内容校验，脚本和外部资源引用会被拒绝。输出格式扩展不扩大参考图输入格式范围。

### 4.4 `seedream-5.5` 的图片参数

已开通 `seedream-5.5` 时，可在上面的生成或编辑示例中替换模型，并按需添加下列字段，无需更换提交或查询路径。以下规格仅适用于使用 TabTab Task API 执行 Seedream 5.5 的渠道。账户开放的规格以及其他兼容渠道的能力以站点配置为准。

| 参数 | 类型 | 可用值与默认值 |
| --- | --- | --- |
| `n` | integer | 默认 `1`，仅支持 `1` |
| `resolution` | string | `1K` 或 `2K`，任务模型默认 `1K`。按分辨率分池时请显式传入 |
| `aspect_ratio` | string | 默认 `1:1`；支持 `21:9`、`2:1`、`16:9`、`3:2`、`4:3`、`1:1`、`3:4`、`2:3`、`9:16`、`1:2`、`9:21` |
| `background` | string | 可选 `opaque` 或 `transparent`；省略由上游按不透明处理。透明背景仅支持 `1:1`、`3:4`、`16:9`、`4:3`、`9:16` |

```json
{
  "model": "seedream-5.5",
  "n": 1,
  "resolution": "1K",
  "aspect_ratio": "1:1",
  "background": "transparent"
}
```

仍需填写 `prompt`，编辑还须提供至少一张有效参考图。没有具备所需规格和参数能力的渠道时，请求在创建任务前被拒绝。其余响应、查询、错误与兼容入口沿用本文规则，无需识别专用错误码。

#### OpenAI 兼容渠道的 4K 尺寸

使用支持像素尺寸的 OpenAI 兼容渠道时，`seedream-5.5` 可传字符串 `"size":"3840x2160"` 指定像素宽高。显式像素尺寸按原宽高发给上游；同时传入 `resolution` 时，档位仍可用于渠道选路。省略 `size` 时，`"resolution":"4K"` 按下表换算，`aspect_ratio` 默认 `1:1`。无对应预设的比例会返回参数错误。实际可用规格和出图尺寸取决于执行渠道。

| `aspect_ratio` | 上游 `size` |
| --- | --- |
| `1:1` | `2880x2880` |
| `2:3` | `2351x3527` |
| `3:2` | `3527x2351` |
| `4:3` | `3325x2494` |
| `3:4` | `2494x3325` |
| `16:9` | `3840x2160` |
| `9:16` | `2160x3840` |
| `21:9` | `4399x1885` |

```json
{
  "model": "seedream-5.5",
  "prompt": "黄昏的海边灯塔",
  "n": 1,
  "resolution": "4K",
  "aspect_ratio": "16:9"
}
```

### 4.5 图片超分

使用 `POST /v1/images/upscales_async` 提交一张原图。模型可选 `upscale-lanczos`（基础放大）、`upscale-span-48`（细节增强）或 `upscale-realesrgan`（去噪增强），以当前 API Key 开通的模型为准。

| 参数 | 类型 | 可用值与默认值 |
| --- | --- | --- |
| `model` | 字符串，必填 | 已开通的超分模型 ID |
| `image` | 字符串或文件，必填 | JSON 填一个公网 HTTPS 直链，最长 8192 字节，无需登录或额外请求头。multipart 上传一个 PNG、JPEG 或静态 WebP 文件 |
| `scale` | 数字，必填 | 1.0–4.0，步长 0.1。JSON 使用数字，multipart 在表单中填写倍率 |
| `output_format` | 字符串，可选 | 默认 `png`，也可填 `jpeg`。需要保留透明度时使用 PNG |

原图与成品的最长边上限为 16,384 像素，总像素上限为 134,400,000。细节增强和去噪增强的原图还受最长边 4,096 像素和总像素 8,400,000 的限制。单文件大小上限为 64 MiB，平台默认单张原图和成品下载上限为 32 MiB。实际字节限制取适用配置中较严格的值。

公网直链示例

```bash
curl --fail-with-body "$BASE_URL/v1/images/upscales_async" \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Idempotency-Key: upscale-url-001' \
  -H 'Content-Type: application/json' \
  -d '{"model":"upscale-lanczos","image":"https://example.com/input.jpg","scale":1.4}'
```

文件上传示例

```bash
curl --fail-with-body "$BASE_URL/v1/images/upscales_async" \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Idempotency-Key: upscale-file-001' \
  -F 'model=upscale-span-48' \
  -F 'image=@input.png' \
  -F 'scale=2.6'
```

受理返回 HTTP 202、`task_id` 和 `query_url`。保存回包中的任务号，用提交时的同一个 Key 请求 `query_url`，或将任务号代入以下查询路径。

```bash
TASK_ID='替换为实际返回的 task_id'
curl --fail-with-body "$BASE_URL/v1/images/upscales_async/$TASK_ID" \
  -H "Authorization: Bearer $API_KEY"
```

`status` 为 `queued` 或 `processing` 时，按 `Retry-After` 继续查询。任务成功且 `result_expired=false` 时下载 `data[0].url`，用 `data[0].width` 和 `data[0].height` 读取实际尺寸。任务失败时查看 `error_code`、`fail_reason` 和 `billing_status`。

提交公网直链时，平台先把原链接交给上游。上游在受理前明确拒绝原图，或已知上游任务确认因下载原图失败结束且未扣费时，平台尝试下载并校验原图。遇到临时网络故障、HTTP 429 或 5xx 时，平台最多尝试下载三次，含首次下载。链接无效、访问被拒绝或图片校验失败时结束回退。校验通过后，平台在原任务内继续用文件处理。

提交响应丢失时，用原 API Key、原幂等键和相同内容重试。已拿到任务号后查询原任务。若原图读取最终失败，可用新幂等键上传文件。

倍率分别应用于宽、高，两项各自四舍五入。每个模型可配置按倍率档或成品像素档计费。按倍率档时，将请求倍率向上匹配 1×、2×、3×、4× 四档。按成品像素档时，使用平台验证的成品宽 × 高，依次匹配不超过 4,200,000、16,800,000、67,200,000 或 134,400,000 像素的档位。

按成品像素档计费时，上传文件按校验后的原图尺寸和倍率估算成品像素并预扣。提交直链且成品尺寸未知时，预扣按该模型四档中最高的配置价计算。成功交付后按适用档位结算并调整差额，确认失败后释放预扣。受理时锁定价格和分组倍率。执行或账务等待核对时，以原任务的 `billing_status` 为准。

### 4.6 Banana 3 图片拆层与分层 SVG

`gemini-nano-banana-3` 可在现有 `POST /v1/images/generations_async` 或 `POST /v1/images/edits_async` 上使用以下可选参数。JSON 和 multipart 使用同名字段，编辑仍须提供参考图。其他模型的同名扩展参数与旧版入口沿用各自的调用规则。普通生图可继续省略这两个字段。

| 字段 | 类型 | 默认和适用范围 |
| --- | --- | --- |
| `output_mode` | string | `standard` 为默认；`layers` 返回独立图片图层；`svg_layers` 返回一个分层 SVG 和一张预览图。 |
| `layer_count` | integer | 仅 `layers` 可用，范围 2–8，默认 4，含背景，属于目标张数。实际返回张数及可选层数取决于已开通的能力。 |

拆层要求 `n=1`，最多一张参考图。本站在当前 API Key 授权的渠道池中，按请求的拆层模式、生成或编辑、分辨率以及适用的目标张数自动选路。拆层模式遇到 `mask`、`output_format`、`background`、`layer`、`max_layers`、`layer_max_count` 或 `task` 等冲突字段时返回 HTTP 400。

不传 `resolution` 时默认 `1K`。SVG 可请求 `1K`、`2K` 或 `4K`，具体取决于可用通道。有些通道仅支持原生 `2K` 分层 SVG，建议显式传 `"resolution":"2K"`。SVG 传 `layer_count`、指定 `8K` 或当前 API Key 没有满足请求的可用能力时均返回 HTTP 400。PNG 拆层的分辨率和目标张数也受可用能力限制。有参考图时建议传与原图接近的 `aspect_ratio`。

以下示例通过 `POST /v1/images/edits_async` 以一张参考图拆分图片图层。

```json
{
  "model": "gemini-nano-banana-3",
  "prompt": "保持构图，将背景、主体和前景分成对齐的独立图层",
  "image": "https://cdn.example/source.jpg",
  "resolution": "2K",
  "aspect_ratio": "3:2",
  "output_mode": "layers",
  "layer_count": 4
}
```

以下示例通过 `POST /v1/images/generations_async` 生成分层 SVG。参考图编辑可以在 `/v1/images/edits_async` 使用同一模式并提供一张参考图。multipart 提交把 `output_mode`、`layer_count` 等参数作为同名表单字段发送，SVG 请求省略 `layer_count`。

```json
{
  "model": "gemini-nano-banana-3",
  "prompt": "生成一张带可编辑标题的分层山景海报",
  "resolution": "2K",
  "aspect_ratio": "3:2",
  "output_mode": "svg_layers"
}
```

用提交时的 API Key 轮询返回的 `query_url`。任务状态为 `succeeded` 时，`data[]` 中的每个拆层成品都有 `url` 和 `mime_type`。SVG 模式用 `role` 区分工程文件和预览图，请按角色查找，响应顺序以实际成品为准。

```json
{
  "data": [
    { "url": "https://cdn.example/layers.svg", "mime_type": "image/svg+xml", "role": "svg" },
    { "url": "https://cdn.example/preview.png", "mime_type": "image/png", "role": "preview" }
  ]
}
```

图片图层可能包含 JPEG 背景图，透明层保留 PNG 格式。分层会重绘局部内容，叠加后可能与参考图存在差异。PNG 拆层按实际交付的有效图片数结算，背景计一张。SVG 按工程文件实际内嵌的光栅图层数整单结算，矢量文字和重复的图层引用免费。PNG 预览默认免费；站点启用预览计费时，预览按同一单价增加一个计费单位。

两种拆层模式按最多 8 个图层预留额度；启用 SVG 预览计费时最多预留 9 个计费单位。任务按实际交付结算并释放差额。所选模式缺少按数量定价时，提交返回 HTTP 400。

## 5. 异步视频

### 5.1 参数与素材格式

三个视频提交路径统一受理任务，但**生成、编辑、延长及各种素材组合均须由所选模型明确支持**。以下字段是现有接口中可使用的形式，不是所有视频模型共同承诺的能力。

| 字段 | 类型 | 用途与约束 |
| --- | --- | --- |
| `model` | string | 必需；选择支持目标操作与素材类型的模型 |
| `prompt` | string | 文生视频必填；其他生成模式按模型要求，编辑／延长必填 |
| `seconds` / `duration` | integer | 时长（整数秒）；建议只填一个，必需性与范围按模型要求；延长时不能同时填写两者 |
| `size`、`resolution`、`aspect_ratio` | string | 模型支持的尺寸、分辨率与比例；不要混用相互冲突的值 |
| `image` / `input_reference` | URL string / object 或文件 | 生成参考图或首帧，允许的字段与来源按模型能力 |
| `last_frame` | URL string / object | 仅支持首尾帧生成的模型使用，并按模型要求提供首帧 |
| `reference_images` | array | 参考图片；数组元素形状、数量上限由模型决定 |
| `reference_videos`、`reference_audios` | array | 参考视频／音频；仅在模型支持该类素材或混合参考时使用 |
| `video` | string / object | 编辑、延长的源视频；支持的 URL、Data URI 或文件标识形式由模型决定 |
| `extension_direction` | string | 仅延长使用；可用方向及省略时行为按模型要求 |
| 其他扩展字段 | 模型规定的类型 | 如音频生成开关；只发送所选模型已支持的字段 |

视频生成允许 JSON，部分模型也接受 multipart；视频编辑和延长**只接受 JSON**。视频请求体上限为 64 MiB，素材本身还受模型与下载校验限制。

#### 5.1.1 参考图文件和 URL 到底怎么写

| 目的 | 写法 | 使用条件 |
| --- | --- | --- |
| JSON 单张参考图／首帧 | `"image": "https://cdn.example.com/first.png"` | 模型支持该字段与 URL 来源 |
| JSON URL 对象 | `"image": {"url":"https://cdn.example.com/first.png"}` | 模型支持该对象形状 |
| JSON 多张参考图 | `"reference_images": ["https://cdn.example.com/a.png","https://cdn.example.com/b.png"]` | 模型支持图片数组；部分模型要求 URL 对象数组 |
| multipart 本机文件 | `-F 'input_reference=@/实际路径/reference.png;type=image/png'` | 模型支持该文件字段与上传方式 |
| 首尾帧 | 同时提供 `image` 与 `last_frame` | 模型声明支持对应别名与首尾帧操作 |
| 源视频 | `"video": "https://media.example.com/source.mp4"` | 编辑或延长模型支持该源格式 |

URL 应直接返回素材内容，可由服务读取，无需浏览器登录或额外授权。JSON URL 前不加 `@`；不要用网盘分享页、本机路径或本站任务号代替素材。数组不要写成逗号拼接的字符串。Data URI、文件标识及专属素材引用并非通用能力，只有已明确支持的模型才能使用。

以下视频示例各展示一个场景。生成示例的 8 秒、720p、16:9 及延长示例的 6 秒，均是待按模型能力调整的示例值；模型不支持某个字段时应删除该字段，要求其他值或额外参数时按已开通能力补齐。

### 5.2 视频生成场景

**文生视频：**将 `YOUR_VIDEO_MODEL` 替换为支持文生视频及所填时长、分辨率的模型。

```bash
curl -i -sS "$BASE_URL/v1/videos/generations_async" \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: video-text-001' \
  --data-binary '{
    "model": "YOUR_VIDEO_MODEL",
    "prompt": "镜头缓慢掠过清晨湖面，柔和自然光",
    "seconds": 8,
    "resolution": "720p",
    "aspect_ratio": "16:9"
  }'
```

**参考素材生视频：**将 `YOUR_VIDEO_REFERENCE_MODEL` 替换为支持所用素材及混合参考的模型。下面展示图片、视频、音频数组的组合；只用参考图时删除后两项，不要保留空占位素材。

```bash
curl -i -sS "$BASE_URL/v1/videos/generations_async" \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: video-reference-001' \
  --data-binary '{
    "model": "YOUR_VIDEO_REFERENCE_MODEL",
    "prompt": "保持参考人物与运动风格，生成连贯镜头",
    "reference_images": ["https://cdn.example.com/reference.png"],
    "reference_videos": ["https://cdn.example.com/motion.mp4"],
    "reference_audios": ["https://cdn.example.com/sound.mp3"],
    "seconds": 8,
    "resolution": "720p",
    "aspect_ratio": "16:9"
  }'
```

若模型的单图模式要求 `image` 或 multipart 文件，应按上表替换参考字段；不能把多素材模型的数组直接复制给所有图生视频模型。

**首尾帧生成：**将 `YOUR_VIDEO_KEYFRAME_MODEL` 替换为支持 `image`／`last_frame` URL 输入的首尾帧模型。两张图分别定义开始与结束画面，其他比例与时长要求按模型设置。

```bash
curl -i -sS "$BASE_URL/v1/videos/generations_async" \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: video-keyframes-001' \
  --data-binary '{
    "model": "YOUR_VIDEO_KEYFRAME_MODEL",
    "prompt": "从首帧自然过渡到尾帧，保持主体一致",
    "image": "https://cdn.example.com/first.png",
    "last_frame": "https://cdn.example.com/last.png",
    "seconds": 8,
    "resolution": "720p"
  }'
```

### 5.3 视频编辑与延长

两种操作均要求 `model`、`prompt`、`video`。`video` 可按模型能力使用 URL 字符串、`{"url":"..."}` 或 `{"file_id":"..."}`，不能用 `source_task_id` 或本站 `task_id` 代替源视频。

**视频编辑：**替换为支持编辑及公网 MP4 输入的模型。部分模型继承源视频尺寸与时长，因此本例不指定这些维度。

```bash
curl -i -sS "$BASE_URL/v1/videos/edits_async" \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: video-edit-001' \
  --data-binary '{
    "model": "YOUR_VIDEO_EDIT_MODEL",
    "prompt": "把天空改成晚霞，保持镜头运动",
    "video": "https://media.example.com/source.mp4"
  }'
```

**视频延长：**替换为支持延长、公网 MP4 输入和所填时长的模型。本例明确使用 `backward`，因此还要求模型支持该延长方向；其他方向的可用值与语义按模型能力调整。

```bash
curl -i -sS "$BASE_URL/v1/videos/extensions_async" \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: video-extend-001' \
  --data-binary '{
    "model": "YOUR_VIDEO_EXTEND_MODEL",
    "prompt": "延续原有镜头运动与场景",
    "video": "https://media.example.com/source.mp4",
    "seconds": 6,
    "extension_direction": "backward"
  }'
```

生成、编辑与延长都按第 2 节保存受理回包并查询，不需要不同的轮询代码。结果保存或结算尚未完成时不要重新生成。

## 6. 统一任务查询与结果

### 6.1 `GET /v1/media/tasks_async/{task_id}`

普通异步图片和视频共用此入口，返回字段随媒体类型变化。HTTP 200 表示查询成功，任务结果以响应中的 `status` 为准。图片超分使用专用查询入口，详见[第 4.5 节](#45-图片超分)。

| 字段 | 说明 |
| --- | --- |
| `task_id`、`media_type` | 本站任务号；媒体类型为 `image` 或 `video` |
| `provider`、`protocol` | 服务返回的只读执行元数据；客户端无需据此选择提交或查询接口 |
| `model`、`request_type` | 视频响应包含；图片公共查询不保证包含 |
| `stage` | `queued`、`generating`、`saving`、`completed`、`failed` |
| `status` | 细分状态；图片生成中常为 `processing`，完成为 `succeeded` |
| `progress` | 0–100 展示进度，不等于完成承诺 |
| `billing_status`、`storage_status` | 计费与存储状态。图片可交付时 `storage_status` 为 `succeeded`，包含上游直链 |
| `quota`、`cost` | 已知费用；图片提供 `quota`，视频还提供 `cost`；示例数值不是固定售价 |
| `error_code`、`fail_reason` / `error_message` | 任务失败原因；图片公共错误码见第 7 节 |
| `data` | 结果数组；图片未有结果时通常省略，视频可为空数组 |
| `result_expired` | 成功任务的产物已过期或已确认物理清理时可返回 `true`，不能再把空结果当作可下载产物 |

| `stage` | 阶段含义 | 客户端处理 |
| --- | --- | --- |
| `queued` | 已受理，等待执行 | 继续查询 |
| `generating` | 正在生成或轮询 | 继续查询 |
| `saving` | 正在保存产物或确认账务 | 等待后处理；失败时联系技术支持恢复原任务 |
| `completed` | 处理已完成 | 检查结果是否可用或已过期 |
| `failed` | 任务失败或执行结果无法确认 | 展示错误；不要自动创建新任务 |

**完成图片响应示例（摘取公共字段）：**

```json
{
  "task_id": "asyncimg_example",
  "media_type": "image",
  "stage": "completed",
  "status": "succeeded",
  "progress": 100,
  "billing_status": "succeeded",
  "storage_status": "succeeded",
  "quota": 500,
  "data": [{"url":"https://api.your-domain.com/v1/media/files/img_0123456789abcdef0123456789abcdef.png"}]
}
```

**完成视频响应示例（摘取公共字段）：**

```json
{
  "task_id": "video_example",
  "media_type": "video",
  "model": "YOUR_VIDEO_MODEL",
  "stage": "completed",
  "status": "succeeded",
  "progress": 100,
  "billing_status": "settled",
  "storage_status": "succeeded",
  "quota": 500000,
  "cost": 1,
  "data": [{
    "url":"https://api.your-domain.com/v1/media/files/vid_0123456789abcdef0123456789abcdef.mp4",
    "content_type":"video/mp4",
    "byte_size":10485760
  }]
}
```

### 6.2 哪些结果算完成

以 `stage=completed`、`status=succeeded` 且 `data` 非空为结果可用条件。图片结果被定时策略确认删除后，查询仍返回 HTTP 200、`status=succeeded`，同时返回 `result_expired=true`、空 `data`；统一媒体查询返回 `storage_status=expired`，任务详情不再提供这些结果链接。图片对象缺失或删除尚未确认时仍按存储不可用处理，不冒充正常清理。产物过期不会把曾经成功的任务改成生成失败：可保留 `status=succeeded`，同时返回 `result_expired=true`、空 `data` 或 `storage_status=expired`。`stage=saving` 且保存／计费失败时，应恢复原任务；不能只看到上游已完成或结果数组非空就认为本站流程成功。

图片在保存或结算期间，统一媒体查询返回 `status: "processing"`、`stage: "saving"` 和 `storage_status: "pending"`，省略 `data`。全部图片可交付且结算完成后，本站保存和上游直链均返回 `status: "succeeded"` 和 `data[].url`，统一媒体查询同时返回 `stage: "completed"` 和 `storage_status: "succeeded"`。公开图片查询省略 `result_source`。

任务默认下载并保存为本站产物。渠道启用上游链接交付后，整单符合直链条件的图片或视频在结算完成后通过 `data[].url` 交付上游链接，保留完整签名参数。视频直链的统一媒体查询返回 `storage_status: "upstream"`、`result_source: "upstream"`，视频产物项包含 `data[].source: "upstream"`。任一产物不符合直链条件时，整单按本站保存流程处理。部分本站保存任务在下载失败后也可按既有规则交付上游链接。

上游链接交付跳过本站文件下载、内容校验和存储，结果不含本站生成的文件 ID、实测尺寸、文件大小或校验和。已返回的上游地址受供应商的有效期和访问规则限制，建议及时保存。任务产物到期后查询停止返回链接，原任务仍为成功，已发生的结算仍可查询。

异步图片任务调用上游同步生成并直接收到 URL 时，也按本次执行渠道设置交付。它沿用上述异步查询状态，结算后才返回结果。标准 `/v1/images/generations` 与 `/v1/images/edits` 的非流式 URL 响应在同一次调用中返回 `data[].url`，本站保存的图片使用 `/v1/media/files/img_…`。上游直链沿用供应商有效期，本站 URL 到期后返回 HTTP 404。显式请求 `b64_json` 和流式响应使用各自的原格式。同步 URL 下载或保存失败时返回 `image_result_storage_failed`，结算失败返回 `image_billing_failed`。网关不会因这两种错误自动再次生成。

### 6.3 结果链接与文件读取

网关下载上游异步图片成品时，可读取公网 HTTP 或 HTTPS 图片直链。最终响应须返回有效图片，链接不得包含内嵌用户名、密码或 URL 片段。每次重定向都检查目标地址，内网地址会被拒绝。

普通已保存图片按实际存储位置提供结果地址，API 查询的 `data[].url` 与任务详情的 `results[].url`、`results[].view_url` 返回相同图片地址：本地存储返回本站 `/v1/media/files/{filename}`；R2 等对象存储配置公开访问地址后，直接返回该域名下的图片地址，不附加签名参数，取图流量直接访问对象存储。切换当前写入通道不会搬迁旧图片，也不会把本地历史文件改成 R2 地址。旧版对象存储配置未填写公开地址时仍使用原本站入口，管理员补填同一存储位置的公开地址后，历史图片也可使用直链。

本站图片文件名为 `img_` 开头，扩展名按实际编码为 `.png`、`.jpg`、`.webp`、`.gif` 或 `.svg`。图片响应示例展示本地存储地址，对象存储和外部图床返回的完整地址以实际响应为准。图床上传失败时按站点策略回退，同一任务的不同图片可以使用不同来源。本站保存的视频文件名为 `vid_` 开头的 `.mp4`。

站点可在保存异步生图和编辑成品时，将未限定输出格式的不透明静态 PNG 以质量 90 转为体积更小的 JPG。显式指定格式、模型固定格式、超分成品和直接交付的上游链接沿用各自的格式规则。

客户端应逐项使用响应中的完整 `data[].url`，保留查询参数并允许 HTTP 跳转，不要假定所有图片同域、一定使用本站文件路径，或自行生成文件名和拼接对象 ID。图床上传重试与回退属于原任务后处理，不要求重新提交生成请求；已有有效回退结果时，任务仍可正常完成。

```bash
export RESULT_URL='把实际响应中的完整结果 URL 粘贴到这里'
curl -L "$RESULT_URL" -o result-file
```

本站 `/v1/media/files/` 文件 URL 不带签名查询参数，读取时不要求额外 Bearer 请求头，是可分享的结果地址。服务仍检查对应任务和产物是否可读、是否过期；视频读取还检查原 Key、所属用户及 IP 限制。任务或产物保留期结束、或图片已确认物理清理后会返回 404，重新查询不能恢复已经过期或删除的文件。

文件入口支持 `GET`、`HEAD`。本站视频还支持单范围 `Range` 读取；合法范围返回 206 和 `Content-Range`，可用 `curl -I "$RESULT_URL"` 或 `curl -H 'Range: bytes=0-1048575' "$RESULT_URL" -o first-part.bin`。

浏览器中直接用 `<img>` 显示外部图片，与通过 `fetch` 读取图片字节是不同能力。下载、放大预览或保存浏览器本地图库需要对象存储、图床及其 CDN 为网页实际 Origin 配置 CORS；跨域读取不应携带本站 Cookie 或 API Key。HTTP 200 或 curl 下载成功不能代替浏览器跨域验收。

R2 等对象存储的公开图片直链无需额外 Bearer 请求头，也不设置签名到期时间；读取时不经过本站任务权限和保留期检查。任务或产物过期后，本站查询不再提供可用结果，但已取得的公开直链何时失效取决于对象实际删除及 CDN 缓存，不能保证到期立即返回 404。

旧版 `/v1/media/objects/{object_id}` 签名视频链接继续按其签名协议读取；收到带查询参数的链接时须原样保留全部参数。对象存储、外部图床与上游直链的访问限制及 HEAD、Range 支持由对应服务决定，不套用本站文件访问语义；本站任务或产物过期也不代表外部副本已被删除。受管画布继续使用原有会话鉴权内容入口。

## 7. 错误和恢复

### 7.1 HTTP 错误与任务失败

接口错误使用以下对象结构；客户端按 HTTP 状态与 `error.code` 处理，不依赖可能调整的文字：

```json
{
  "error": {
    "type": "invalid_request_error",
    "code": "invalid_request",
    "message": "具体错误说明"
  }
}
```

| HTTP | 常见原因 |
| --- | --- |
| 400 | 请求格式、必填字段、模型操作、素材或参数范围无效；包括不适用的 GIF 帧参数 |
| 401 | API Key 或账户不可用 |
| 403 | IP、分组、模型或其他访问权限不满足，或异步能力不可用 |
| 404 | 任务不属于当前 Key，或结果对象不可访问 |
| 409 | 幂等 Key 对应不同请求，或原幂等任务不可恢复读取 |
| 413 | 请求体超过上限 |
| 429 | 请求频率、上传容量或异步队列容量限制；按 `Retry-After` 等待 |
| 503 | 数据库、队列、密钥、存储或执行能力暂不可用 |

已受理任务失败时，查询可以仍返回 HTTP 200，此时读取 `stage`、`status` 与失败信息。图片公共 `error_code`：

| 错误码 | 含义 | 错误码 | 含义 |
| --- | --- | --- | --- |
| 601 | 内容／安全策略拒绝 | 608 | 执行未知、超时或已结束 |
| 602 | 参考图拉取失败 | 609 | 存储或账务确认失败 |
| 603 | 图片容量暂不可用 | 610 | 未分类上游错误 |
| 604 | 请求或尺寸无效 | 611 | 上游参考图数量超限 |
| 605 | 上游频率限制 | 612 | 缺少上游要求的参考图 |
| 606 | 上游临时故障 | 613 | 提示词或输入图无法处理 |
| 607 | 图片结果缺失或无效 | | |

视频不使用这组 601–613 分类，应读取其 `error_message` 及任务、计费、存储状态。

### 7.2 任务恢复

已受理任务使用受理时冻结的计价，后续价格变化不会重定价。生成成功但保存或结算失败时，恢复原任务的后处理；不要重新生成来修复磁盘或下载问题。视频上游已生成但本站保存失败时，已产生费用仍可能保留。

保留 `task_id`、提交时间、HTTP 错误码和任务失败信息联系技术支持。对 `execution_unknown`、`storage_failed`、`billing_failed` 不进行无条件重新提交。

## 8. 模型能力与服务可用性

使用前确认账户已开通模型、目标操作、素材组合、尺寸与时长。提交成功还取决于账户额度、访问权限、异步运行和存储服务状态；示例没有承诺所有部署均开放所有场景。

模型名占位符只解决调用写法，不能代替实际能力配置。未知模型、未开放操作或不支持的素材组合可能在受理前拒绝；受理之后仍可能发生上游生成、保存与结算失败。

## 9. 旧版兼容入口

以下入口继续保留既有协议。新增接入优先使用本文 `_async` 路径；旧提交回包与查询格式不自动变成统一媒体协议。

| 方法与路径 | 用途 |
| --- | --- |
| `POST /v1/images/generations_oa`、`POST /v1/images/edits_oa` | 旧版图片生成／编辑；适用型号同样支持第 4.3 节格式参数 |
| `POST /v1/chat/completions_gm` | 旧 messages 形状的图片提交 |
| `POST /v1/uploads/images_sc` | 旧 SC 单图上传，成功返回 200 |
| `POST /v1/images/generations_sc` | 旧 SC 图片提交 |
| `GET /v1/images/tasks_async/{task_id}`、`GET /v1/tasks_sc/{task_id}` | 旧图片任务查询及别名 |
| `POST /v1/videos`、`POST /v1/videos/edits`、`POST /v1/videos/extensions` | 既有视频任务协议，返回 `id`，按原 `GET /v1/videos/{id}` 查询 |

旧 messages、SC 上传与素材引用须保持各自协议，不能直接替换成本篇 JSON。同步 `/v1/images/generations`、`/v1/images/edits` 不会因使用相同模型而自动转为异步任务。

## 10. 当日异步生图统计与异步视频扩展

### 10.1 请求与统计范围

| 方法与路径 | 范围 | 响应 `object` |
| --- | --- | --- |
| `GET /v1/images/tasks_async/stats` | 持久化异步图片 | `async_image.stats` |
| `GET /v1/videos/tasks_async/stats` | 持久化异步视频，含生成／编辑／延长 | `async_video.stats` |
| `GET /v1/media/tasks_async/stats` | 上述两类合计 | `async_media.stats` |

```bash
curl -sS "$BASE_URL/v1/media/tasks_async/stats" \
  -H "Authorization: Bearer $API_KEY"
```

统计使用 API Key 所属账户身份，包含该账户所有 Key 与工作台任务，**不限于当前 Key**；这与单任务查询必须使用原提交 Key 的规则不同。只接受 Bearer API Key，额度耗尽仍可读取；Key、账户和 IP 限制必须有效。

无需请求体，不提供日期、时区、用户或 Key 筛选参数。按响应 `timezone` 的自然日及任务创建时间归属 `date`，不是按完成时间或固定 24 小时统计。旧版只保存在普通任务表的视频、音乐等任务不在此范围，同一持久化视频不会因关联上游记录重复计数。受理前被拒绝的请求不计入任务数，幂等重放不会重复增加请求数。

### 10.2 成功响应

```json
{
  "object": "async_media.stats",
  "date": "2026-11-06",
  "timezone": "Asia/Shanghai",
  "balance": 12.5,
  "today_requests": 20,
  "success_count": 15,
  "failure_count": 3,
  "success_rate": 83.3333333333
}
```

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `object` | string | 对应所查询的媒体统计类型 |
| `date`、`timezone` | string | 当前服务统计日期与时区 |
| `balance` | number | 账户完整钱包余额，按服务的 `QuotaPerUnit` 折算；不是 Token 数量或当前 Key 剩余额度，不按媒体类型分摊，也不应用界面币种汇率 |
| `today_requests` | integer | 当天创建的任务数，包含处理中、成功和失败；多产物任务计一次 |
| `success_count` | integer | 当前已成功的当天任务数 |
| `failure_count` | integer | 当前失败的当天任务数，包含执行未知、保存失败、计费失败和过期任务 |
| `success_rate` | number | `success_count / (success_count + failure_count) * 100`；分母为 0 时返回 0 |

失败按查询时的持久化状态统计，恢复后按新状态计数。所有统计响应带 `Cache-Control: no-store`。无法可靠读取统计或余额时返回错误，不把错误解释为余额 0。

### 10.3 统计错误

| HTTP | `error.code` | 说明 |
| --- | --- | --- |
| 401 | `authentication_error` | Key／账户／IP 无效；统一消息为 `invalid API key` |
| 429 | `rate_limit_exceeded` | 频率限制；按 `Retry-After` 等待 |
| 500 | `stats_unavailable` | 余额、统计或时区数据暂不可用 |
| 503 | `stats_unavailable` | 当前实例未提供所需统计能力 |

仍使用第 7 节的 `error` 对象结构；401 的 `error.type` 为 `authentication_error`，429 为 `rate_limit_error`，500／503 为 `server_error`。错误响应同样禁止缓存。

## 11. 异步音频

`seed-audio-1.5` 支持通过提示词生成音频，也可使用图片或音频作为参考，或为输入视频配音。模型须对当前 API Key 开通。任务按次计费，单价以站点配置为准。

### 11.1 创建任务

使用 `POST /v1/audio/generations`，提交 JSON 并带上 `Authorization: Bearer <API_KEY>`、`Content-Type: application/json` 和 `Idempotency-Key`。幂等键长度为 1–128 个 UTF-8 字节。

| 字段 | 类型 | 要求 |
| --- | --- | --- |
| `model` | string | 必填，填写 `seed-audio-1.5` |
| `prompt` | string | 必填，非空。携带参考素材时，用 `@1`、`@2` 等引用每项素材 |
| `images` | string[] | 可选，最多 1 张，单张不超过 10 MiB |
| `videos` | string[] | 可选，最多 1 段，MP4 或 MOV，4–360 秒，单段不超过 200 MiB |
| `audios` | string[] | 可选，最多 6 段，MP3 或 WAV，每段 2–30 秒，单段不超过 15 MiB |

素材使用服务端能直接下载的 HTTP(S) URL。图片须单独作为参考。视频可搭配音频。编号按图片、视频、音频及各数组中的顺序排列，从 `@1` 开始，须覆盖每项素材，且不能引用不存在的编号。

纯提示词生成音频

```bash
curl -sS -i "$BASE_URL/v1/audio/generations" \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: seed-audio-001' \
  --data-binary '{
    "model": "seed-audio-1.5",
    "prompt": "请用普通话自然朗读：你好，欢迎使用音频生成。"
  }'
```

给视频配音并参考音色时，用新的幂等键提交下方 JSON。视频对应 `@1`，音频对应 `@2`。

```json
{
  "model": "seed-audio-1.5",
  "prompt": "给 @1 的视频配音，参考 @2 的音色，朗读：今天我们从这里出发。",
  "videos": ["https://files.example.com/scene.mp4"],
  "audios": ["https://files.example.com/voice.wav"]
}
```

首次受理返回 **HTTP 202**。保存回包中的 `id`，也可用 `Location` 响应头给出的查询路径。

```json
{
  "id": "task_audio_example",
  "model": "seed-audio-1.5",
  "status": "queued",
  "created_at": 1765600000,
  "updated_at": 1765600000
}
```

### 11.2 查询与下载

使用创建任务的账户查询，将示例任务号替换为实际 `id`。

```bash
curl -sS "$BASE_URL/v1/audio/generations/task_audio_example" \
  -H "Authorization: Bearer $API_KEY"
```

HTTP 200 表示查询成功。`queued` 表示等待处理，`processing` 表示正在处理，`completed` 表示已完成，`failed` 表示任务失败。`created_at` 和 `updated_at` 为 Unix 秒级时间戳。

```json
{
  "id": "task_audio_example",
  "model": "seed-audio-1.5",
  "status": "completed",
  "created_at": 1765600000,
  "updated_at": 1765600010,
  "url": "https://files.example.com/generated-audio.mp3"
}
```

完成后用 `url` 下载音频或配音视频。任务失败时读取 `error.message`。

### 11.3 幂等重试

提交超时或返回 5xx 时，用同一个 API Key、原 `Idempotency-Key` 和逐字节相同的 JSON 请求体重试。已受理的任务会返回原 `id`，响应带 `X-Idempotency-Replayed: true`，重放不会重复创建或计费。对同一幂等键提交不同的有效请求体时返回 HTTP 409。若原请求仍在提交，可能返回 HTTP 503 和 `Retry-After`，按该头等待后再用原请求重试。修改提示词或素材时使用新的幂等键。

# 家听 × 小爱音箱

一个人一套 Docker Compose。Songloft 和 MIoT 插件负责接收小爱音箱的点歌指令，Go 服务负责用该用户的家听设备令牌搜索、选择音源和生成临时播放链接。完成扫码后，两项服务常驻服务器，个人电脑可以关机。

```mermaid
flowchart LR
    S[小爱音箱] -->|语音| M[小米云]
    M <-->|指令和播放控制| P[Songloft + MIoT]
    P -->|内部搜索| B[家听控制服务]
    B -->|设备令牌| J[家听]
    S -->|HTTPS 临时链接| B
    B -->|可直连时返回 307| S
    S -->|直连| A[授权音源]
    J -->|需要转发时| B
```

## 首次部署

需要一台可运行 Docker Compose v2 的 Linux 服务器、一个有有效 HTTPS 证书的独立域名，以及能使用设备令牌的家听实例。家听端需要部署 [外部设备授权变更](https://github.com/indiefun/pwa-music/pull/1) 或包含同等功能的版本。在家听「账户设置 → 外部设备授权」生成本人令牌。控制服务复用现有搜索、同曲备选和播放接口。

```bash
git clone https://github.com/sfm1500/jiating-xiaoai.git
cd jiating-xiaoai
cp .env.example .env
chmod 600 .env
openssl rand -hex 24
vi .env
```

把随机字符串用作 `ADMIN_PASSWORD`，设置下列各项。域名均填 HTTPS 根地址，省略末尾路径。

| 变量 | 用途 |
| --- | --- |
| `COMPOSE_PROJECT_NAME` | 单独的项目名，如 `xiaoai-alice`，决定网络及数据卷名称 |
| `PUBLIC_URL` | 分配给这套控制服务的公网域名，如 `https://speaker.example.com` |
| `JIATING_URL` | 现有家听域名，如 `https://music.example.com` |
| `JIATING_TOKEN` | 家听签发的 `jt_` 开头的完整令牌，直接粘贴原值 |
| `ADMIN_USERNAME` / `ADMIN_PASSWORD` | 这套 Songloft 的管理员账号与密码，密码至少 12 位 |
| `PLAY_PORT` / `ADMIN_PORT` | 服务器回环端口，默认 18090 和 58091 |
| `DIRECT_PLAY` | 默认 `true`。音箱无法跟随跳转或音源限制访问 IP 时可设为 `false` |

### 配置反向代理

以宿主机上的 Caddy 为例。把域名和端口换成实际值。仅将 `/play/*` 交给播放服务，保留原始路径和 Range 请求头。音箱和服务器上的 Songloft 都需要能通过公网域名访问这个路径。临时链接可以播放对应歌曲，请避免记录完整路径。

```caddyfile
speaker.example.com {
    handle /play/* {
        reverse_proxy 127.0.0.1:18090
    }
    handle {
        respond 404
    }
}
```

若反向代理也在 Docker 内，可在该实例的代理容器上通过宿主机网络访问上述回环端口。请把 `8091` 内部搜索和 `58091` 管理接口留在私网。

### 启动

```bash
docker compose config --quiet
docker compose pull
docker compose up -d --wait
curl -fsS http://127.0.0.1:18090/healthz
docker compose ps
```

`ok` 表示已连接 Songloft，并成功写入 MIoT 设置。首次启动会从镜像内安装校验过的插件。已有的插件会继续使用。家听授权与真实音箱需要在首次点歌时验证。

Linux amd64 服务器如果无法访问 GHCR，可从 [Releases](https://github.com/sfm1500/jiating-xiaoai/releases) 取回预构建镜像及校验文件。以下命令使用最近一次发布的版本。

```bash
base=https://github.com/sfm1500/jiating-xiaoai/releases/latest/download
archive=jiating-xiaoai-linux-amd64.tar.gz
curl -fLO "$base/$archive"
curl -fLO "$base/$archive.sha256"
sha256sum -c "$archive.sha256" && docker load -i "$archive"
docker compose pull songloft
docker compose up -d --no-build --pull never --wait
```

也可在服务器从源码构建，适用于 GHCR 不可用或 CPU 架构不同的情况。需要访问 Docker Hub、Alpine 软件源和 GitHub Release。

```bash
docker compose build bridge
docker compose pull songloft
docker compose up -d --no-build --pull never --wait
```

### 绑定音箱

1. 在个人电脑上运行 `ssh -N -L 15891:127.0.0.1:58091 user@server`，替换服务器账号和地址。若更改了 `ADMIN_PORT`，同步修改命令中右侧的 58091。
2. 保持隧道开启，在浏览器访问 `http://127.0.0.1:15891/`，用 `.env` 中的管理员账号登录。进入 MIoT 插件，用音箱所属账号的米家 App 扫码授权，选择并启用要接管的音箱。
3. 在原来控制这台音箱的实例中暂停语音接管，避免两个实例同时响应。对音箱说「小爱同学，播放〈歌名〉」。使用家听时省略「本地歌曲」四个字，这个口令会限定到 Songloft 本地曲库。
4. 听到所选曲目后即可关闭 SSH 隧道。授权过期时重新扫码。

## 播放策略和资源

- 先检查原曲的 HTTPS MP3 直链，失败后请求家听匹配的同曲备选，再尝试家听转发。直连取决于家听的 `MUSIC_DIRECT_ORIGINS` 配置和音源可用性。每次搜索有 32 秒总预算，直连阶段最多 16 秒。实际尝试数量受剩余时间限制。
- 音箱拿到的是随机链接，有效期两小时，内存最多保留 128 个。再次使用超过一分钟的直链时重新解析。令牌仅由控制服务发给所配置的家听。重启控制服务后需重新点歌。
- 转发 MP3 支持 HEAD 和 Range。其他格式通过 FFmpeg 按需转成 192 kbps MP3，单路运行，按顺序播放。音频不写入曲库。直连跳转后，服务无法判断音箱是否出声。音箱直连失败可设 `DIRECT_PLAY=false` 并运行 `docker compose up -d --wait`。播放中断或拖动到非零位置时需重新点歌。
- Go 服务只用标准库，最多并发 3 个搜索、6 个播放请求、1 路转码。Compose 内存上限分别为控制服务 128 MiB、Songloft 384 MiB，CPU 上限分别为 0.75 核和 1 核。实际占用随插件、转码和播放负载变化。
- 管理员密码和家听令牌放在私有 `.env`。Songloft 的 `data` 卷保存小米登录状态。服务器管理员具备访问这些数据的能力。日志、备份和卷按私人数据管理。

## 更新与维护

```bash
git pull --ff-only
docker compose pull
docker compose up -d --wait
docker compose logs --tail 50 bridge
```

- `main` 通过测试后发布 Linux amd64 镜像 `ghcr.io/sfm1500/jiating-xiaoai:latest` 和完整提交 SHA 标签。回退时将 `BRIDGE_IMAGE` 改为所需提交标签。自建镜像更新时重复源码构建步骤。
- 宿主版本由 `SONGLOFT_VERSION` 指定，插件可在 Songloft 插件管理中单独升级。更新前备份 `data` 卷。每次启动控制服务会重新设置外部搜索源、外部优先、语音监听、时区和服务地址。请使用独立的 Songloft 实例。
- 令牌重置后更新 `.env`，运行 `docker compose up -d --wait`。搜索返回 401 或 403 时检查设备授权和家听版本。若启动卡在登录阶段，请核对 Songloft 账号、密码和插件状态。
- 新增同事时使用独立目录并更换项目名、两个宿主端口、域名、管理员密码和家听令牌。每人单独扫码。保留原项目名即可在更新时复用原有数据卷。

## 开发

```bash
go test ./...
go vet ./...
```

测试使用模拟 HTTP 服务和静音数据。安装 FFmpeg 可运行转码测试。镜像构建时下载并校验 [MIoT 原版插件](https://github.com/songloft-org/songloft-plugin-miot/releases/tag/v2026.12.23.0)。[Songloft](https://github.com/songloft-org/songloft) 独立运行。本仓库代码采用 Apache-2.0 许可证，第三方组件遵循各自许可证。

# MetaTube SDK Go

[![Build Status][build-badge]](https://github.com/metatube-community/metatube-sdk-go/actions)
[![Go Version][go-badge]](https://github.com/metatube-community/metatube-sdk-go/blob/main/go.mod)
[![License][license-badge]](https://github.com/metatube-community/metatube-sdk-go/blob/main/LICENSE)
[![GitHub Stars][stars-badge]](https://star-history.com/#metatube-community/metatube-sdk-go&Date)
[![Releases][release-badge]](https://github.com/metatube-community/metatube-sdk-go/releases)

[build-badge]: https://img.shields.io/github/actions/workflow/status/metatube-community/metatube-sdk-go/docker.yml?style=flat-square&branch=main&logo=data%3Aimage%2Fsvg%2Bxml%3Bbase64%2CPHN2ZyBmaWxsPSJ3aGl0ZXNtb2tlIiB4bWxucz0iaHR0cDovL3d3dy53My5vcmcvMjAwMC9zdmciIHdpZHRoPSIxNiIgaGVpZ2h0PSIxNiIgdmlld0JveD0iMCAwIDE2IDE2Ij48cGF0aCBkPSJNMCAxLjc1QzAgLjc4NC43ODQgMCAxLjc1IDBoMy41QzYuMjE2IDAgNyAuNzg0IDcgMS43NXYzLjVBMS43NSAxLjc1IDAgMCAxIDUuMjUgN0g0djRhMSAxIDAgMCAwIDEgMWg0di0xLjI1QzkgOS43ODQgOS43ODQgOSAxMC43NSA5aDMuNWMuOTY2IDAgMS43NS43ODQgMS43NSAxLjc1djMuNUExLjc1IDEuNzUgMCAwIDEgMTQuMjUgMTZoLTMuNUExLjc1IDEuNzUgMCAwIDEgOSAxNC4yNXYtLjc1SDVBMi41IDIuNSAwIDAgMSAyLjUgMTFWN2gtLjc1QTEuNzUgMS43NSAwIDAgMSAwIDUuMjVabTEuNzUtLjI1YS4yNS4yNSAwIDAgMC0uMjUuMjV2My41YzAgLjEzOC4xMTIuMjUuMjUuMjVoMy41YS4yNS4yNSAwIDAgMCAuMjUtLjI1di0zLjVhLjI1LjI1IDAgMCAwLS4yNS0uMjVabTkgOWEuMjUuMjUgMCAwIDAtLjI1LjI1djMuNWMwIC4xMzguMTEyLjI1LjI1LjI1aDMuNWEuMjUuMjUgMCAwIDAgLjI1LS4yNXYtMy41YS4yNS4yNSAwIDAgMC0uMjUtLjI1WiIvPjwvc3ZnPg%3D%3D
[go-badge]: https://img.shields.io/github/go-mod/go-version/metatube-community/metatube-sdk-go?style=flat-square&color=00ADD8&logo=go&logoColor=white
[license-badge]: https://img.shields.io/github/license/metatube-community/metatube-sdk-go?style=flat-square&color=D22128&logo=apache&logoColor=white
[stars-badge]: https://img.shields.io/github/stars/metatube-community/metatube-sdk-go?style=flat-square&color=yellow&logo=github
[release-badge]: https://img.shields.io/github/v/release/metatube-community/metatube-sdk-go?style=flat-square&logo=data%3Aimage%2Fsvg%2Bxml%3Bbase64%2CPHN2ZyBmaWxsPSJ3aGl0ZXNtb2tlIiB4bWxucz0iaHR0cDovL3d3dy53My5vcmcvMjAwMC9zdmciIHdpZHRoPSIxNiIgaGVpZ2h0PSIxNiIgdmlld0JveD0iMCAwIDE2IDE2Ij48cGF0aCBkPSJNMSA3Ljc3NVYyLjc1QzEgMS43ODQgMS43ODQgMSAyLjc1IDFoNS4wMjVjLjQ2NCAwIC45MS4xODQgMS4yMzguNTEzbDYuMjUgNi4yNWExLjc1IDEuNzUgMCAwIDEgMCAyLjQ3NGwtNS4wMjYgNS4wMjZhMS43NSAxLjc1IDAgMCAxLTIuNDc0IDBsLTYuMjUtNi4yNUExLjc1MiAxLjc1MiAwIDAgMSAxIDcuNzc1Wm0xLjUgMGMwIC4wNjYuMDI2LjEzLjA3My4xNzdsNi4yNSA2LjI1YS4yNS4yNSAwIDAgMCAuMzU0IDBsNS4wMjUtNS4wMjVhLjI1LjI1IDAgMCAwIDAtLjM1NGwtNi4yNS02LjI1YS4yNS4yNSAwIDAgMC0uMTc3LS4wNzNIMi43NWEuMjUuMjUgMCAwIDAtLjI1LjI1Wk02IDVhMSAxIDAgMSAxIDAgMiAxIDEgMCAwIDEgMC0yWiIvPjwvc3ZnPg%3D%3D

MetaTube SDK and API server in Golang. See the [documentation](https://metatube-community.github.io) for setup.

## Features

- Supported platforms
    - Linux
    - Darwin
    - Windows
    - BSD(s)
- Supported databases
    - [SQLite](https://gitlab.com/cznic/sqlite)
    - [PostgreSQL](https://github.com/jackc/pgx)
- Image processing
    - Auto cropping
    - Badge support
    - Face detection
    - Image hashing
- RESTful API
- 30+ providers
- Text translation

## Installation

To install the SDK, you need [Go](https://go.dev/) installed (**go1.27+ is required**), then run:

```sh
go get -u github.com/metatube-community/metatube-sdk-go
```

### JavDB CookieCloud session (optional)

JavDB can lazily synchronize browser cookies from a CookieCloud server before
searching or loading a detail page. Configure all three required variables on
the MetaTube server; the refresh interval defaults to ten minutes.

```sh
MT_MOVIE_PROVIDER_JAVDB__COOKIECLOUD_HOST=https://cookiecloud.example.com
MT_MOVIE_PROVIDER_JAVDB__COOKIECLOUD_UUID=<cookiecloud-uuid>
MT_MOVIE_PROVIDER_JAVDB__COOKIECLOUD_PASSWORD=<cookiecloud-end-to-end-password>
# Optional:
MT_MOVIE_PROVIDER_JAVDB__COOKIECLOUD_REFRESH_INTERVAL=10m
MT_MOVIE_PROVIDER_JAVDB__COOKIECLOUD_USER_AGENT=<browser-user-agent>
# Optional rotating JavDB domain. The CookieCloud browser session must include this domain.
MT_MOVIE_PROVIDER_JAVDB__BASE_URL=https://javdb580.com/
```

Only cookies for `javdb.com`, an approved `javdb<digits>.com` mirror (and
their subdomains), or `jdbstatic.com` (and its subdomains) are imported.
Credentials stay in memory and are never logged or persisted by the SDK.

### JavDB 原站与 AutoFilm 会话

影片（`JavDB`）与演员（`JavDBActor`）提供程序默认使用 JavDB 原站，并共享同一个会话协调器。旧镜像已停服。使用 AutoFilm 自动登录时，两组提供程序的 CookieCloud 设置应指向 AutoFilm 的同一份独立导出记录（相同 Host、UUID、Password 与原站 `BASE_URL`）。浏览器共享记录保留给原有读取方。未启用远程联动时，影片与演员提供程序在遇到原站登录跳转或普通 HTTP 403 时，均可按需强刷 CookieCloud 并重试一次。

如需开启与 AutoFilm 的会话失效自动联动重登续刮，可额外配置以下 5 个进程级环境变量：

```sh
MT_JAVDB_AUTOFILM_BASE_URL=http://192.168.50.100:7070
MT_JAVDB_AUTOFILM_REFRESH_TOKEN=<32-to-128-url-safe-refresh-token>
MT_JAVDB_CALLBACK_TOKEN=<32-to-128-url-safe-callback-token>
# Optional:
MT_JAVDB_RECOVERY_WAIT=75s
MT_JAVDB_RECOVERY_BUDGET=92s
```

- `MT_JAVDB_AUTOFILM_BASE_URL` 仅接受 `http://` 或 `https://` 根地址（禁止 userinfo、query、fragment 及非根路径），内部通知客户端禁用环境代理与重定向。
- `MT_JAVDB_AUTOFILM_REFRESH_TOKEN` 与 `MT_JAVDB_CALLBACK_TOKEN` 均须为 32～128 位 URL 安全字符且**互不相同**；前者用于调用 AutoFilm 刷新接口，后者用于独立鉴权 MetaTube 内部回调接口 `POST /v1/internal/javdb/session-refreshed`（独立于普通 API `-token` 鉴权）。
- 上述 URL 与双向令牌均为空时静默关闭远程联动；若配置不完整、非法或电影/演员 CookieCloud 绑定不一致，服务仅输出脱敏配置错误并降级关闭远程联动，不会阻断启动。

同机部署可让两组 `COOKIECLOUD_HOST` 使用容器能直连的内网地址。使用环境代理时，把这个主机名或 IP 加入 `NO_PROXY` 和 `no_proxy`，保留原有条目。重建前核对 Compose 实际渲染结果，避免启动终端的代理变量覆盖项目配置。

`JavDBActor` 搜索会保留主名或别名与查询一致且仅对应一个原站 ID 的结果。同一别名对应多位演员时，仍按原有主名相似度筛选。

```sh
MT_MOVIE_PROVIDER_JAVDB__MIRROR_ENABLED=false
MT_ACTOR_PROVIDER_JAVDBACTOR__MIRROR_ENABLED=false
```

旧版镜像兼容说明

- 原站的 Cookie 和认证信息只用于原站请求。
- For mirror queries only, `FC2-PPV-<number>` is normalized to
  `FC2-<number>`. Media file naming, library scanning, and ProviderId handling
  are unchanged.
- This is a backend mirror only. No source files need to be renamed, the
  existing Emby ProviderId format is unaffected, and neither the plugin UI nor
  AutoFilm download/organization configuration needs any change.
- 若刷新后仍未登录，请在会话提供方检查登录是否成功、导出是否已回读确认，并核对两组提供程序使用的记录。
- To disable the mirror and roll back to origin-only lookups, set
  `MT_MOVIE_PROVIDER_JAVDB__MIRROR_ENABLED=false`. Existing cached metadata
  may take priority over network results; force a metadata refresh in the
  client after changing this setting. See
  [docs/javdb-mirror.md](docs/javdb-mirror.md) for troubleshooting.

### AV-LEAGUE actor enrichment

AV-LEAGUE is the primary Japanese JAV actor provider. When an AV-LEAGUE
actor is fetched, MetaTube performs a strict, unique-name/alias match against
`JavDBActor` and appends only the JavDB name, aliases, and avatar. The
AV-LEAGUE provider ID, homepage, and structured profile fields remain the
source of truth. JavDB errors and ambiguous matches are ignored so the
primary metadata is not lost.

The actor provider can use the same optional CookieCloud session with the
following variables:

```sh
MT_ACTOR_PROVIDER_JAVDBACTOR__COOKIECLOUD_HOST=https://cookiecloud.example.com
MT_ACTOR_PROVIDER_JAVDBACTOR__COOKIECLOUD_UUID=<cookiecloud-uuid>
MT_ACTOR_PROVIDER_JAVDBACTOR__COOKIECLOUD_PASSWORD=<cookiecloud-end-to-end-password>
# Optional:
MT_ACTOR_PROVIDER_JAVDBACTOR__COOKIECLOUD_REFRESH_INTERVAL=10m
MT_ACTOR_PROVIDER_JAVDBACTOR__COOKIECLOUD_USER_AGENT=<browser-user-agent>
MT_ACTOR_PROVIDER_JAVDBACTOR__BASE_URL=https://javdb580.com/
```

Cached actor records are enriched once per process within the retry window;
use a forced metadata refresh after enabling this feature to update existing
records immediately.

## Credits

| Library                                                         | Description                                                                                          |
|-----------------------------------------------------------------|------------------------------------------------------------------------------------------------------|
| [gocolly/colly](https://github.com/gocolly/colly)               | Elegant Scraper and Crawler Framework for Golang                                                     |
| [gin-gonic/gin](https://github.com/gin-gonic/gin)               | Gin is a HTTP web framework written in Go                                                            |
| [gorm.io/gorm](https://gorm.io/)                                | The fantastic ORM library for Golang                                                                 |
| [esimov/pigo](https://github.com/esimov/pigo)                   | Fast face detection, pupil/eyes localization and facial landmark points detection library in pure Go |
| [grafana/sobek](https://github.com/grafana/sobek)               | EcmaScript/JavaScript engine in pure Go                                                              |
| [modernc.org/sqlite](https://gitlab.com/cznic/sqlite)           | Package sqlite is a CGo-free port of SQLite/SQLite3                                                  |
| [corona10/goimagehash](https://github.com/corona10/goimagehash) | Go Perceptual image hashing package                                                                  |
| [antchfx/htmlquery](https://github.com/antchfx/htmlquery)       | htmlquery is golang XPath package for HTML query                                                     |
| [gen2brain/jpegli](https://github.com/gen2brain/jpegli)         | Go encoder/decoder for JPEG based on jpegli                                                          |

## License

[Apache-2.0 License](https://github.com/metatube-community/metatube-sdk-go/blob/main/LICENSE)

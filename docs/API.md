# Bililive-go API

## `GET /api/info` Get app info
- Request:
    ```text
    method: GET
    path: http://127.0.0.1:8080/api/info
    ```
- Response:
    ```json
    {
      "app_name": "BiliLive-go",
      "app_version": "0.5.0-rc.3-3-g31ceeda",
      "build_time": "2020-05-05_01:07:16",
      "git_hash": "31ceeda8f508ba5546cfdefef5f3945828a87651",
      "pid": 33295,
      "platform": "darwin/amd64",
      "go_version": "go1.14.2"
    }
    ```
        
## `GET /api/lives` Get all live info 
- Request:  
    ```text
    method: GET
    path: http://127.0.0.1:8080/api/lives
    ```
- Response:   
    ```json
    [
      {
        "id": "212d9c98c7b376b730d4336bb49f6d3f",
        "live_url": "https://live.bilibili.com/14917277",
        "platform_cn_name": "哔哩哔哩",
        "host_name": "湊-阿库娅Official",
        "room_name": "【B站限定】棉花糖＆唱歌！！！！",
        "status": false,
        "listening": true,
        "recording": false
      },
      {
        "id": "63dc965c77d3d81058c92c3e38822256",
        "live_url": "https://live.bilibili.com/11588230",
        "platform_cn_name": "哔哩哔哩",
        "host_name": "白上吹雪Official",
        "room_name": "古老niconico老人会with☆乐园",
        "status": false,
        "listening": true,
        "recording": false
      },
      {
        "id": "dfb964a56725bbad165cb9ea1ef8ac5b",
        "live_url": "https://live.bilibili.com/1030",
        "platform_cn_name": "哔哩哔哩",
        "host_name": "怕上火暴王老菊",
        "room_name": "直播做饭",
        "status": false,
        "listening": true,
        "recording": false
      }
    ]
    ```
        
## `GET /api/lives/{id}` Get live info by id
- Request:  
    ```text
    method: GET
    path: http://127.0.0.1:8080/api/lives/212d9c98c7b376b730d4336bb49f6d3f
    ```
- Response:
    ```json
    {
      "id": "212d9c98c7b376b730d4336bb49f6d3f",
      "live_url": "https://live.bilibili.com/14917277",
      "platform_cn_name": "哔哩哔哩",
      "host_name": "湊-阿库娅Official",
      "room_name": "【B站限定】棉花糖＆唱歌！！！！",
      "status": false,
      "listening": true,
      "recording": false
    }
    ```
        
### 抖音直播间的可用流

普通详情请求返回最近一次取流的缓存。已开播的抖音房间可用 `GET /api/lives/{id}?refresh_streams=1` 主动刷新，也适用于仅提醒的房间。刷新不会启动或中断录制。

- `available_streams` 包含画质标识、名称、格式、可选的标称参数及 `attributes_for_stream_select`。列表不包含临时播放地址。
- 真原画（`real_origin`）的标称宽高可来自房间信息。未配置选流偏好时优先真原画，两档标称宽高都有效且原画（`origin`）的总像素数更大时选原画。
- `available_stream_attributes` 用于筛选候选，`available_streams_updated_at` 是上次获取时间的 Unix 秒数。
- `recorder_status.stream_quality` 表示实际选中的档位。实际视频参数见 `actual_resolution`、`actual_video_codec` 和 `actual_video_bitrate`。

## `POST /api/lives/{id}/switchStream` 切换录制流

将所选条目的 `quality` 和 `attributes_for_stream_select` 分别作为 `quality` 和 `attributes` 提交。例如，以下请求选择抖音真原画 FLV。

```json
{
  "quality": "real_origin",
  "attributes": {"画质": "real_origin", "format_name": "flv", "index": "0"}
}
```

选择会保存到房间的 `stream_preference`。已在录制的房间会保存当前文件并重新开始录制。其余房间在下次录制时使用新偏好。真原画缺失、无法播放或只有音频时，优先回退至原画 FLV，已保存的偏好不变。

## `POST /api/lives` Add live
- Request:  
    ```text
    method: POST
    path: http://127.0.0.1:8080/api/lives
    body: 
        [
            {
                "url": "https://live.bilibili.com/14917277",
                "listen": true
            }
        ]
    ```
- Response:
    ```json
    [
        {
            "id": "212d9c98c7b376b730d4336bb49f6d3f",
            "live_url": "https://live.bilibili.com/14917277",
            "platform_cn_name": "哔哩哔哩",
            "host_name": "湊-阿库娅Official",
            "room_name": "【B站限定】棉花糖＆唱歌！！！！",
            "status": false,
            "listening": true,
            "recording": false
        }
    ]
    ```        
        
## `DELETE /api/lives/{id}` Delete live by id
- Request:  
    ```text
    method: DELETE
    path: http://127.0.0.1:8080/api/lives/212d9c98c7b376b730d4336bb49f6d3f
    ```
- Response:
    ```json
    {
        "err_no": 0,
        "err_msg": "",
        "data": "OK"
    }
    ```

## `GET /api/lives/{id}/start` Start listen live by id
- Request:  
    ```text
    method: GET
    path: http://127.0.0.1:8080/api/lives/212d9c98c7b376b730d4336bb49f6d3f/start
    ```
- Response:
    ```json
    {
        "id": "212d9c98c7b376b730d4336bb49f6d3f",
        "live_url": "https://live.bilibili.com/14917277",
        "platform_cn_name": "哔哩哔哩",
        "host_name": "湊-阿库娅Official",
        "room_name": "【B站限定】棉花糖＆唱歌！！！！",
        "status": false,
        "listening": true,
        "recording": false
    }
    ```
        
## `GET /api/lives/{id}/stop` Stop listen and record live by id
- Request:  
    ```text
    method: GET
    path: http://127.0.0.1:8080/api/lives/212d9c98c7b376b730d4336bb49f6d3f/stop
    ```
- Response:
    ```json
    {
        "id": "212d9c98c7b376b730d4336bb49f6d3f",
        "live_url": "https://live.bilibili.com/14917277",
        "platform_cn_name": "哔哩哔哩",
        "host_name": "湊-阿库娅Official",
        "room_name": "【B站限定】棉花糖＆唱歌！！！！",
        "status": false,
        "listening": false,
        "recording": false
    }
    ```
        
## `GET /api/config` Get config info
- Request:  
    ```text
    method: GET
    path: http://127.0.0.1:8080/api/config
    ```
- Response:
    ```json
    {
      "RPC": {
        "Enable": true,
        "Bind": "127.0.0.1:8080"
      },
      "Debug": false,
      "Interval": 15,
      "OutPutPath": "/tmp",
      "Feature": {
        "UseNativeFlvParser": false
      },
      "LiveRooms": null
    }
    ```
        
## `PUT /api/config` Save lives info to config file
- Request:  
    ```text
    method: PUT
    path: http://127.0.0.1:8080/api/config
    ```
- Response:
    ```json
    {
        "err_no": 0,
        "err_msg": "",
        "data": "OK"
    }
    ```

## `GET /api/raw-config` Get raw config file
- Request:
    ```text
    method: GET
    path: http://127.0.0.1:8080/api/raw-config
    ```
- Response:
    ```json
    {
        "config": "rpc:\n  enable: true\n  bind: 0.0.0.0:8080\ndebug: false\ninterval: 15\nout_put_path: ./\nfeature:\n  use_native_flv_parser: false\nlive_rooms:\n- url: https://www.huya.com/991111\n  is_listening: false\nout_put_tmpl: \"\"\nvideo_split_strategies:\n  on_room_name_changed: false\n  max_duration: 0s\ncookies:\n  live.douyin.com: name1=qwer;name2=asdf;aaaa\non_record_finished:\n  convert_to_mp4: true\n  delete_flv_after_convert: false\ntimeout_in_us: 50000000\n"
    }
    ```

## `PUT /api/raw-config` Save the whole config file
- Request:
    ```text
    method: PUT
    path: http://127.0.0.1:8080/api/raw-config
    body:
        {
            "config": "rpc:\n  enable: true\n  bind: 0.0.0.0:8080\ndebug: false\ninterval: 15\nout_put_path: ./\nfeature:\n  use_native_flv_parser: false\nlive_rooms:\n- url: https://www.huya.com/991111\n  is_listening: false\nout_put_tmpl: \"\"\nvideo_split_strategies:\n  on_room_name_changed: false\n  max_duration: 0s\ncookies:\n  live.douyin.com: name1=qwer;name2=asdf;aaaa\non_record_finished:\n  convert_to_mp4: true\n  delete_flv_after_convert: false\ntimeout_in_us: 50000000\n"
        }
    ```
- Response:
    ```json
    {
        "err_no": 0,
        "err_msg": "",
        "data": "OK"
    }
    ```

## 平台与房间的视频分片策略

以下更新入口支持 `video_split_strategies`：

- `PATCH /api/config/platforms/{platform}`：平台覆盖。
- `PATCH /api/config/rooms/id/{id}`：按直播间 ID 更新。
- `PATCH /api/config/rooms/{url}`：按 URL 更新，URL 需要编码。

```json
{
  "video_split_strategies": {
    "on_room_name_changed": true,
    "max_duration": 600000000000,
    "max_file_size": "1GB"
  }
}
```

`max_duration` 在 JSON API 中以纳秒为单位（上例为 10 分钟），在 YAML 中使用 `10m` 等时长格式；WebUI 以秒显示。`max_file_size` 支持字节数或 `1GB`、`500MB` 等字符串。

三个字段作为一组，按“全局 → 平台 → 房间”覆盖。首次设置覆盖时，未提供的字段为零值；更新已有覆盖时，未提供的字段保留原值。显式 `false` 或 `0` 可禁用对应策略；省略整个 `video_split_strategies` 不修改当前设置。非零最大时长至少为 1 分钟。未知字段、类型错误、无效文件大小或负数限制会返回 HTTP 400，且不会提交配置。发送以下内容清除当前层的整组覆盖，恢复继承上一级配置：

```json
{"video_split_strategies": null}
```

WebUI 的平台和房间配置提供“覆盖视频分片策略”开关，关闭并保存即恢复继承。运行中的下载器不会立即重建，文件大小等启动参数从下一次录制启动起使用新值。

原生 FLV 下载器不支持按最大时长和最大文件大小分片，需要这两种策略时应使用 FFmpeg 或录播姬。原生 FLV 的限制提示也按房间最终配置判断。

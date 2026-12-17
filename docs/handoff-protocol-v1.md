# 通用局域网接力协议 v1

此协议用于开心果 Android、红果 TV Next、贝小果 iOS 15、N1 Go Web 桥接等能够直接访问同一局域网 TCP 服务的端。

## 1. 设备信息查询（无副作用）

请求是一行 UTF-8 JSON，末尾为 LF：

```json
{"protocol":1,"type":"device_info","transferId":"probe-uuid"}
```

响应必须回显相同 `transferId`：

```json
{
  "protocol":1,"type":"device_info_ack","transferId":"probe-uuid","accepted":true,
  "deviceId":"stable-install-id","displayName":"iPhone 13 Pro",
  "manufacturer":"Apple","model":"iPhone14,2","shortCode":"99aabb",
  "deviceType":"phone","platform":"ios","appName":"贝小果","appVersion":"1.0.76",
  "capabilities":["device_info","play_ack_v2"]
}
```

查询不得改变播放器状态。设备 ID 应在单次安装/本地 profile 内稳定，短编号只用于人类辨认，不可替代完整 ID 做目标校验。设备类型使用 `phone`、`tablet` 或 `tv`。

## 2. 播放交接与回执

请求也为单行 JSON：

```json
{
  "protocol":1,"type":"play","transferId":"transfer-uuid",
  "targetDeviceId":"stable-install-id","seriesId":"series-key","seriesTitle":"短剧名",
  "episode":5,"positionMs":83000,
  "senderName":"客厅电视","senderDeviceId":"sender-id",
  "senderDeviceType":"tv","senderPlatform":"android"
}
```

接收端必须先验证协议、目标设备 ID、剧集/集数、播放位置和消息长度，再按原生播放器的真实结果回执。成功示例：

```json
{
  "protocol":1,"type":"play_ack","transferId":"transfer-uuid",
  "accepted":true,"state":"playing","deviceId":"stable-install-id",
  "displayName":"iPhone 13 Pro","deviceType":"phone","platform":"ios","appName":"贝小果",
  "message":"iPhone 13 Pro 已开始播放《短剧名》第 5 集 (01:23)",
  "seriesId":"series-key","seriesTitle":"短剧名","episode":5,"positionMs":83000
}
```

`transferId` 必须与当前请求匹配；如果回执提供 `state`，只有 `playing` 可表示成功。重复请求必须幂等且不得伪造成功回执；失败、取消、超时应有明确状态。调用方在已发送播放请求但没收到回执时应显示“结果未知”，不能擅自重试并造成重复切集。

## 3. 共同边界与部署说明

- 协议版本为 `1`；UTF-8 单行 JSON 上限 8KiB；集数范围 1–100000；播放进度范围 0 至七天（毫秒）。
- 只传剧集标识、剧名、集数、进度与设备元数据；不得传媒体签名 URL、播放地址或解密密钥。
- N1 服务端只允许对发现到的私有/链路本地 IP 发起 TCP 探测/交接，且要设置连接、读取、并发与取消上限。
- Bonjour/mDNS 只用于同一局域网的设备发现。公开 Cloudflare Worker 本身不具备访问用户家庭 LAN 的网络接口；CF/CF Next 必须通过 N1、本地代理或用户启动的局域网助手来真正发现/连接电视，不能假装云端已完成投屏。
- iOS 端以 Network.framework 实现 TCP；Android 端以 Socket；N1 以 Go TCP；传输内容字段名称和成功语义保持一致。


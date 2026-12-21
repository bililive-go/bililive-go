package configs

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bililive-go/bililive-go/src/pkg/ratelimit"
	"github.com/bililive-go/bililive-go/src/types"
	"gopkg.in/yaml.v3"
)

// RPC info.
type RPC struct {
	Enable bool   `yaml:"enable" json:"enable"`
	Bind   string `yaml:"bind" json:"bind"`
	// SSE 配置
	SSEListThreshold int `yaml:"sse_list_threshold" json:"sse_list_threshold"` // 监控列表超过此阈值时仅为详情页启用SSE
}

var defaultRPC = RPC{
	Enable:           true,
	Bind:             ":8080",
	SSEListThreshold: 50, // 默认50个直播间
}

func (r *RPC) verify() error {
	if r == nil {
		return nil
	}
	if !r.Enable {
		return nil
	}
	if _, err := net.ResolveTCPAddr("tcp", r.Bind); err != nil {
		return fmt.Errorf("无效的RPC绑定地址: %w", err)
	}
	return nil
}

// Feature info.
type Feature struct {
	// DownloaderType 指定使用的下载器类型
	// 可选值: "ffmpeg" (默认), "native" (内置FLV解析器), "bililive-recorder" (BililiveRecorder CLI)
	DownloaderType DownloaderType `yaml:"downloader_type,omitempty" json:"downloader_type,omitempty"`

	// UseNativeFlvParser 已废弃，保留用于向后兼容
	// 如果设置为 true 且 DownloaderType 为空，则会自动转换为 DownloaderType = "native"
	UseNativeFlvParser         bool `yaml:"use_native_flv_parser,omitempty" json:"use_native_flv_parser,omitempty"`
	RemoveSymbolOtherCharacter bool `yaml:"remove_symbol_other_character" json:"remove_symbol_other_character"`

	// EnableFlvProxySegment 启用 FLV 代理分段功能（仅对 FFmpeg 下载器生效）
	// 当检测到视频编码参数变化（新的 SPS/PPS）时，会主动断开连接触发 FFmpeg 分段
	// 这可以避免因编码参数变化导致的花屏问题
	EnableFlvProxySegment bool `yaml:"enable_flv_proxy_segment,omitempty" json:"enable_flv_proxy_segment,omitempty"`

	// FfmpegReconnect 断线自动重连（默认关闭），仅对 FFmpeg 下载器的 http/https 流生效
	// 网络切换（有线 ↔ WiFi）等短暂断网后重新连接直播源并继续写同一个文件，
	// 避免同一场直播被切成多个文件。
	// FLV 流由本地探测代理负责重连并接续时间戳（FFmpeg 无感知），其余流使用 FFmpeg 自身的 -reconnect 参数。
	FfmpegReconnect bool `yaml:"ffmpeg_reconnect,omitempty" json:"ffmpeg_reconnect,omitempty"`
}

// GetEffectiveDownloaderType 获取实际生效的下载器类型
// 处理向后兼容：如果设置了旧的 UseNativeFlvParser，则转换为对应的 DownloaderType
func (f *Feature) GetEffectiveDownloaderType() DownloaderType {
	if f.DownloaderType != "" && f.DownloaderType.IsValid() {
		return f.DownloaderType
	}
	// 向后兼容：如果设置了 UseNativeFlvParser，转换为 native
	if f.UseNativeFlvParser {
		return DownloaderNative
	}
	return DownloaderFFmpeg
}

// DanmakuConfig 弹幕录制配置
type DanmakuConfig struct {
	FontSize         int    `yaml:"font_size" json:"font_size"`                                       // 字体大小 (12~120)
	FontName         string `yaml:"font_name" json:"font_name"`                                       // 字体名称
	ScrollArea       string `yaml:"scroll_area" json:"scroll_area"`                                   // 滚动区域: full(全屏), top(顶部半屏), bottom(底部半屏), quarter(1/4屏), three-quarter(3/4屏)
	ScrollTime       int    `yaml:"scroll_time" json:"scroll_time"`                                   // 弹幕滚过屏幕的秒数 (5~20)
	Resolution       string `yaml:"resolution" json:"resolution"`                                     // 播放分辨率
	Outline          *int   `yaml:"outline,omitempty" json:"outline,omitempty"`                       // 描边粗细 (0~4)，nil 表示使用默认值
	Opacity          *int   `yaml:"opacity,omitempty" json:"opacity,omitempty"`                       // 文字不透明度 (0~255)，nil 表示使用默认值
	RecordGift       *bool  `yaml:"record_gift,omitempty" json:"record_gift,omitempty"`               // 是否录制礼物（哔哩哔哩）
	RecordDouyuGift  *bool  `yaml:"record_douyu_gift,omitempty" json:"record_douyu_gift,omitempty"`   // 是否录制礼物（斗鱼）
	RecordDouyinGift *bool  `yaml:"record_douyin_gift,omitempty" json:"record_douyin_gift,omitempty"` // 是否录制礼物（抖音）
	RecordHuyaGift   *bool  `yaml:"record_huya_gift,omitempty" json:"record_huya_gift,omitempty"`     // 是否录制礼物（虎牙）
	RecordGuard      *bool  `yaml:"record_guard,omitempty" json:"record_guard,omitempty"`             // 是否录制上舰
	RecordSuperChat  *bool  `yaml:"record_super_chat,omitempty" json:"record_super_chat,omitempty"`   // 是否录制SC
	ShowUsername     *bool  `yaml:"show_username,omitempty" json:"show_username,omitempty"`           // 是否显示弹幕发送人（适用于全部消息类型）
	GuardPosition    string `yaml:"guard_position,omitempty" json:"guard_position"`                   // 上舰位置: bottom-left, bottom-right, top-left, top-right
	ScPosition       string `yaml:"sc_position,omitempty" json:"sc_position"`                         // SC位置: bottom-left, bottom-right, top-left, top-right
}

func BoolPtr(b bool) *bool { return &b }
func IntPtr(i int) *int    { return &i }

var defaultDanmakuConfig = DanmakuConfig{
	FontSize:         36,
	FontName:         "Microsoft YaHei",
	ScrollArea:       "full",
	ScrollTime:       10,
	Resolution:       "1920x1080",
	Outline:          IntPtr(1),
	Opacity:          IntPtr(255),
	RecordGift:       BoolPtr(true),
	RecordDouyuGift:  BoolPtr(true),
	RecordDouyinGift: BoolPtr(true),
	RecordHuyaGift:   BoolPtr(true),
	RecordGuard:      BoolPtr(true),
	RecordSuperChat:  BoolPtr(true),
	ShowUsername:     BoolPtr(false),
	GuardPosition:    "bottom-left",
	ScPosition:       "bottom-left",
}

// validScrollAreas 支持的滚动区域
var validScrollAreas = map[string]bool{
	"full":          true, // 全屏滚动
	"top":           true, // 仅在屏幕上半部分滚动
	"bottom":        true, // 仅在屏幕下半部分滚动
	"quarter":       true, // 仅在屏幕上1/4部分滚动
	"three-quarter": true, // 仅在屏幕上3/4部分滚动
}

// validResolutions 支持的分辨率列表
var validResolutions = map[string]bool{
	"1920x1080": true,
	"1280x720":  true,
	"2560x1440": true,
	"3840x2160": true,
}

// validMessagePositions 支持的消息位置
var validMessagePositions = map[string]bool{
	"bottom-left":  true,
	"bottom-right": true,
	"top-left":     true,
	"top-right":    true,
}

// SetDefaults 将空字段设为默认值（应在 Validate 之前调用）
func (d *DanmakuConfig) SetDefaults() {
	d.SetDefaultsWithPlatform("")
}

// SetDefaultsWithPlatform 将空字段设为默认值，platformKey 用于跳过不适用平台的字段。
func (d *DanmakuConfig) SetDefaultsWithPlatform(platformKey string) {
	if d.FontSize == 0 {
		d.FontSize = defaultDanmakuConfig.FontSize
	}
	if d.FontName == "" {
		d.FontName = defaultDanmakuConfig.FontName
	}
	if d.ScrollArea == "" {
		d.ScrollArea = "full"
	}
	if d.ScrollTime == 0 {
		d.ScrollTime = defaultDanmakuConfig.ScrollTime
	}
	if d.Resolution == "" {
		d.Resolution = "1920x1080"
	}
	if d.Outline == nil {
		d.Outline = IntPtr(*defaultDanmakuConfig.Outline)
	}
	if d.Opacity == nil {
		d.Opacity = IntPtr(*defaultDanmakuConfig.Opacity)
	}
	if d.ShowUsername == nil {
		d.ShowUsername = BoolPtr(*defaultDanmakuConfig.ShowUsername)
	}
	// Bilibili 专属字段
	if platformKey == "" || platformKey == "bilibili" {
		if d.RecordGift == nil {
			d.RecordGift = BoolPtr(true)
		}
		if d.RecordGuard == nil {
			d.RecordGuard = BoolPtr(true)
		}
		if d.RecordSuperChat == nil {
			d.RecordSuperChat = BoolPtr(true)
		}
		if d.GuardPosition == "" {
			d.GuardPosition = "bottom-left"
		}
		if d.ScPosition == "" {
			d.ScPosition = "bottom-left"
		}
	} else {
		d.RecordGift = nil
		d.RecordGuard = nil
		d.RecordSuperChat = nil
		d.GuardPosition = ""
		d.ScPosition = ""
	}
	// 斗鱼专属字段
	if platformKey == "" || platformKey == "douyu" {
		if d.RecordDouyuGift == nil {
			d.RecordDouyuGift = BoolPtr(true)
		}
	} else {
		d.RecordDouyuGift = nil
	}
	// 抖音专属字段
	if platformKey == "" || platformKey == "douyin" {
		if d.RecordDouyinGift == nil {
			d.RecordDouyinGift = BoolPtr(true)
		}
	} else {
		d.RecordDouyinGift = nil
	}
	// 虎牙礼物只在全局补默认值，平台、房间未指定时保留 nil 以继承上级配置。
	if platformKey == "" && d.RecordHuyaGift == nil {
		d.RecordHuyaGift = BoolPtr(true)
	} else if platformKey != "" && platformKey != "huya" {
		d.RecordHuyaGift = nil
	}
}

// Validate 验证弹幕配置参数的有效性
func (d *DanmakuConfig) Validate() error {
	return d.ValidateWithPlatform("")
}

// ValidateWithPlatform 验证弹幕配置参数的有效性，同时根据平台清理不适用的字段。
func (d *DanmakuConfig) ValidateWithPlatform(platformKey string) error {
	d.SetDefaultsWithPlatform(platformKey)
	if d.FontSize < 12 || d.FontSize > 120 {
		return fmt.Errorf("字体大小必须在 12~120 之间，当前值: %d", d.FontSize)
	}
	if d.FontName == "" {
		return fmt.Errorf("字体名称不能为空")
	}
	if !validScrollAreas[d.ScrollArea] {
		return fmt.Errorf("不支持的滚动区域: %s，可选值: full, top, bottom, quarter, three-quarter", d.ScrollArea)
	}
	if d.ScrollTime < 5 || d.ScrollTime > 20 {
		return fmt.Errorf("滚动时间必须在 5~20 秒之间，当前值: %d", d.ScrollTime)
	}
	if !validResolutions[d.Resolution] {
		return fmt.Errorf("不支持的分辨率: %s，可选值: 1920x1080, 1280x720, 2560x1440, 3840x2160", d.Resolution)
	}
	if *d.Outline < 0 || *d.Outline > 4 {
		return fmt.Errorf("描边粗细必须在 0~4 之间，当前值: %d", *d.Outline)
	}
	if *d.Opacity < 0 || *d.Opacity > 255 {
		return fmt.Errorf("文字不透明度必须在 0~255 之间，当前值: %d", *d.Opacity)
	}
	if d.GuardPosition != "" && !validMessagePositions[d.GuardPosition] {
		return fmt.Errorf("不支持的上舰消息位置: %s，可选值: bottom-left, bottom-right, top-left, top-right", d.GuardPosition)
	}
	if d.ScPosition != "" && !validMessagePositions[d.ScPosition] {
		return fmt.Errorf("不支持的SC消息位置: %s，可选值: bottom-left, bottom-right, top-left, top-right", d.ScPosition)
	}
	return nil
}

// mergeDanmakuConfig 合并弹幕配置，override 中的非零/非nil值覆盖 base
// *bool/*int 字段：nil 表示继承，非 nil 表示覆盖
func mergeDanmakuConfig(base, override *DanmakuConfig) DanmakuConfig {
	if override == nil {
		result := *base
		result.clonePointerFields()
		return result
	}
	result := *base
	if override.FontSize != 0 {
		result.FontSize = override.FontSize
	}
	if override.FontName != "" {
		result.FontName = override.FontName
	}
	if override.ScrollArea != "" {
		result.ScrollArea = override.ScrollArea
	}
	if override.ScrollTime != 0 {
		result.ScrollTime = override.ScrollTime
	}
	if override.Resolution != "" {
		result.Resolution = override.Resolution
	}
	if override.Outline != nil {
		result.Outline = IntPtr(*override.Outline)
	}
	if override.Opacity != nil {
		result.Opacity = IntPtr(*override.Opacity)
	}
	if override.RecordGift != nil {
		result.RecordGift = override.RecordGift
	}
	if override.RecordDouyuGift != nil {
		result.RecordDouyuGift = override.RecordDouyuGift
	}
	if override.RecordDouyinGift != nil {
		result.RecordDouyinGift = override.RecordDouyinGift
	}
	if override.RecordHuyaGift != nil {
		result.RecordHuyaGift = override.RecordHuyaGift
	}
	if override.RecordGuard != nil {
		result.RecordGuard = override.RecordGuard
	}
	if override.RecordSuperChat != nil {
		result.RecordSuperChat = override.RecordSuperChat
	}
	if override.ShowUsername != nil {
		result.ShowUsername = override.ShowUsername
	}
	if override.GuardPosition != "" {
		result.GuardPosition = override.GuardPosition
	}
	if override.ScPosition != "" {
		result.ScPosition = override.ScPosition
	}
	// 合并结果会被 recorder 直接持有，换上新指针才不会让后续写回顺带改掉 base/override
	result.clonePointerFields()
	return result
}

// clonePointerFields 给 d 的每个 *int/*bool 字段换一个新指针。
// yaml.Unmarshal 对非 nil 指针是"顺着指针原地写入"，而 defaultConfig.Danmaku 是按值拷贝
// 出来的，指针仍指向包级 defaultDanmakuConfig；不换新指针的话本次 YAML 里的
// outline/opacity/record_* 会永久改写包级默认值，之后 NewConfig() 与
// GetDefaultDanmakuConfig()（房间级配置的兜底来源）都会拿到被污染的值。
func (d *DanmakuConfig) clonePointerFields() {
	d.Outline = dupIntPtr(d.Outline)
	d.Opacity = dupIntPtr(d.Opacity)
	d.RecordGift = dupBoolPtr(d.RecordGift)
	d.RecordDouyuGift = dupBoolPtr(d.RecordDouyuGift)
	d.RecordDouyinGift = dupBoolPtr(d.RecordDouyinGift)
	d.RecordHuyaGift = dupBoolPtr(d.RecordHuyaGift)
	d.RecordGuard = dupBoolPtr(d.RecordGuard)
	d.RecordSuperChat = dupBoolPtr(d.RecordSuperChat)
	d.ShowUsername = dupBoolPtr(d.ShowUsername)
}

func dupIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	return IntPtr(*p)
}

func dupBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	return BoolPtr(*p)
}

// GetDefaultDanmakuConfig 返回弹幕配置的默认值。
// 返回值里的指针字段是新分配的：直接把包级默认值的指针交给调用方，
// 调用方（handler 保存房间覆盖配置、merger 合并结果）一旦顺着指针写入，
// 就会污染所有后续读取的默认值。
func GetDefaultDanmakuConfig() DanmakuConfig {
	d := defaultDanmakuConfig
	d.clonePointerFields()
	return d
}

// StripIrrelevantDanmakuFields 根据平台移除不适用的弹幕配置字段，避免 config 中存储无用数据。
func StripIrrelevantDanmakuFields(d *DanmakuConfig, platformKey string) {
	if platformKey != "bilibili" {
		d.RecordGift = nil
		d.RecordGuard = nil
		d.RecordSuperChat = nil
		d.GuardPosition = ""
		d.ScPosition = ""
	}
	if platformKey != "douyu" {
		d.RecordDouyuGift = nil
	}
	if platformKey != "huya" {
		d.RecordHuyaGift = nil
	}
	if platformKey != "douyin" {
		d.RecordDouyinGift = nil
	}
}

// StripAllIrrelevantDanmakuFields 对所有房间执行平台字段清理。
func (c *Config) StripAllIrrelevantDanmakuFields() {
	for i := range c.LiveRooms {
		if c.LiveRooms[i].Danmaku != nil {
			platformKey := GetPlatformKeyFromUrl(c.LiveRooms[i].Url)
			StripIrrelevantDanmakuFields(c.LiveRooms[i].Danmaku, platformKey)
		}
	}
}

// migrateDanmakuOpacity 把老配置里遗留的 opacity=128 视为"未设置"并升到 255。
// 旧版本默认写 128，但当时该值只落到 BorderStyle=1 样式的 BackColour 上，渲染结果
// 与 255 完全相同；opacity 现在按"文字不透明度"生效，若不升级，升级后所有存量房间
// 的弹幕会突然变成半透明。
// 只由 Config.DanmakuOpacityMigrated 闸门调用一次，因此新版面板上重新选定的 128
// 会原样保留；也不能让 SetDefaults 做这件事——那会把 API 提交的 128 也悄悄改掉。
func migrateDanmakuOpacity(d *DanmakuConfig) {
	if d != nil && d.Opacity != nil && *d.Opacity == 128 {
		d.Opacity = IntPtr(255)
	}
}

// VideoSplitStrategies info.
type VideoSplitStrategies struct {
	OnRoomNameChanged bool          `yaml:"on_room_name_changed" json:"on_room_name_changed"`
	MaxDuration       time.Duration `yaml:"max_duration" json:"max_duration"`
	MaxFileSize       ByteSize      `yaml:"max_file_size" json:"max_file_size"`
}

// Validate 校验各层级共用的视频分片限制，0 表示关闭限制。
func (s VideoSplitStrategies) Validate() error {
	if s.MaxDuration < 0 || s.MaxFileSize.Bytes() < 0 {
		return fmt.Errorf("最大时长和文件大小不能为负数")
	}
	if s.MaxDuration > 0 && s.MaxDuration < time.Minute {
		return fmt.Errorf("单个视频的最大录制时长最小值为 1 分钟")
	}
	return nil
}

// UploadTiming 上传时机
type UploadTiming string

const (
	// UploadTimingImmediate 录制完成后立即上传原始文件
	UploadTimingImmediate UploadTiming = "immediate"
	// UploadTimingAfterProcess 后处理（修复/转换）完成后上传
	UploadTimingAfterProcess UploadTiming = "after_process"
)

// CloudUpload 云上传配置
type CloudUpload struct {
	Enable               bool     `yaml:"enable" json:"enable"`                                               // 是否启用云上传
	StorageName          string   `yaml:"storage_name" json:"storage_name"`                                   // 使用的 OpenList 存储名称
	UploadPathTmpl       string   `yaml:"upload_path_tmpl" json:"upload_path_tmpl"`                           // 上传路径模板
	DeleteAfterUpload    bool     `yaml:"delete_after_upload" json:"delete_after_upload"`                     // 上传成功后仅删除已上传的文件
	DeleteAllAfterUpload bool     `yaml:"delete_all_after_upload" json:"delete_all_after_upload"`             // 上传成功后删除全部文件（含中间产物）
	UploadSubtitles      bool     `yaml:"upload_subtitles" json:"upload_subtitles"`                           // 是否上传关联的 .ass 弹幕字幕文件
	AdditionalStorages   []string `yaml:"additional_storages,omitempty" json:"additional_storages,omitempty"` // 额外存储（支持多目标上传）
}

// On record finished actions.
type OnRecordFinished struct {
	ConvertToMp4          bool         `yaml:"convert_to_mp4" json:"convert_to_mp4"`
	DeleteFlvAfterConvert bool         `yaml:"delete_flv_after_convert" json:"delete_flv_after_convert"`
	CustomCommandline     string       `yaml:"custom_commandline" json:"custom_commandline"`
	FixFlvAtFirst         bool         `yaml:"fix_flv_at_first" json:"fix_flv_at_first"`
	SaveCover             bool         `yaml:"save_cover" json:"save_cover"`                       // 保存视频第一帧作为封面图（.jpg）
	CloudUpload           CloudUpload  `yaml:"cloud_upload" json:"cloud_upload"`                   // 云上传配置
	UploadTiming          UploadTiming `yaml:"upload_timing" json:"upload_timing"`                 // 上传时机
	BurnSubtitles         bool         `yaml:"burn_subtitles" json:"burn_subtitles"`               // 烧录弹幕字幕到视频（硬编码）
	BurnSubtitlesCodec    string       `yaml:"burn_subtitles_codec" json:"burn_subtitles_codec"`   // 烧录用视频编码器，默认 libx264
	BurnSubtitlesCrf      string       `yaml:"burn_subtitles_crf" json:"burn_subtitles_crf"`       // 烧录用 CRF 质量值，默认 18
	BurnSubtitlesPreset   string       `yaml:"burn_subtitles_preset" json:"burn_subtitles_preset"` // 烧录用编码预设，默认 medium
	BurnDeleteAss         bool         `yaml:"burn_delete_ass" json:"burn_delete_ass"`             // 烧录后删除 ASS 文件
	BurnDeleteSource      bool         `yaml:"burn_delete_source" json:"burn_delete_source"`       // 烧录后删除源视频文件
}

type Log struct {
	OutPutFolder string `yaml:"out_put_folder" json:"out_put_folder"`
	SaveLastLog  bool   `yaml:"save_last_log" json:"save_last_log"`
	SaveEveryLog bool   `yaml:"save_every_log" json:"save_every_log"`
	// RotateDays 指定按"天"为单位滚动日志时，最多保留的天数（<=0 表示不清理）
	RotateDays int `yaml:"rotate_days" json:"rotate_days"`
}

// 通知服务所需配置
type Notify struct {
	SendRecordingSummary bool     `yaml:"send_recording_summary" json:"send_recording_summary"` // 录制结束后推送录制文件摘要
	Telegram             Telegram `yaml:"telegram" json:"telegram"`
	Email                Email    `yaml:"email" json:"email"`
	Ntfy                 Ntfy     `yaml:"ntfy" json:"ntfy"`
	Bark                 Bark     `yaml:"bark" json:"bark"`
	WxPusher             WxPusher `yaml:"wxpusher" json:"wxpusher"`
	Gotify               Gotify   `yaml:"gotify" json:"gotify"`
}

type Telegram struct {
	Enable           bool   `yaml:"enable" json:"enable"`
	WithNotification bool   `yaml:"withNotification" json:"withNotification"`
	BotToken         string `yaml:"botToken" json:"botToken"`
	ChatID           string `yaml:"chatID" json:"chatID"`
}

type Email struct {
	Enable         bool   `yaml:"enable" json:"enable"`
	SMTPHost       string `yaml:"smtpHost" json:"smtpHost"`
	SMTPPort       int    `yaml:"smtpPort" json:"smtpPort"`
	SenderEmail    string `yaml:"senderEmail" json:"senderEmail"`
	SenderPassword string `yaml:"senderPassword" json:"senderPassword"`
	RecipientEmail string `yaml:"recipientEmail" json:"recipientEmail"`
}

// TaskQueue 任务队列配置
type TaskQueue struct {
	MaxConcurrent int `yaml:"max_concurrent" json:"max_concurrent"` // 最大并发任务数
}

var defaultTaskQueue = TaskQueue{
	MaxConcurrent: 3,
}

// ProxyEntry 单个代理配置项
type ProxyEntry struct {
	Enable bool   `yaml:"enable" json:"enable"`
	URL    string `yaml:"url" json:"url"`
}

// Proxy 代理配置
// 支持通用代理、信息获取代理和下载代理三个层级
// 优先级：专用代理（如果设置）> 通用代理 > 系统环境变量
type Proxy struct {
	// Enable 是否启用配置的代理（false 时使用系统环境变量 HTTP_PROXY 等）
	Enable bool `yaml:"enable" json:"enable"`
	// URL 代理地址，支持 http://host:port 或 socks5://host:port
	URL string `yaml:"url" json:"url"`

	// InfoProxy 信息获取专用代理（覆盖通用设置）
	// 用于获取直播间信息、平台 API 请求等
	// 注意：通过 bililive-tools 间接获取信息的平台（如抖音）暂不受此代理设置影响
	InfoProxy *ProxyEntry `yaml:"info_proxy,omitempty" json:"info_proxy,omitempty"`

	// DownloadProxy 下载专用代理（覆盖通用设置）
	// 用于下载直播流数据
	DownloadProxy *ProxyEntry `yaml:"download_proxy,omitempty" json:"download_proxy,omitempty"`
}

var defaultProxy = Proxy{
	Enable: false,
	URL:    "",
}

// OpenListConfig OpenList 服务配置
type OpenListConfig struct {
	URL      string `yaml:"url" json:"url"`               // 已有 OpenList 服务地址（留空时启动内置实例）
	Port     int    `yaml:"port" json:"port"`             // OpenList 监听端口（默认 5244）
	DataPath string `yaml:"data_path" json:"data_path"`   // OpenList 数据目录（留空使用默认路径）
	Username string `yaml:"username" json:"username"`     // OpenList 管理员用户名
	Password string `yaml:"password" json:"password"`     // OpenList 管理员密码
	Token    string `yaml:"token,omitempty" json:"token"` // OpenList API Token（优先于用户名密码）
}

const DefaultOpenListPort = 5244

var defaultOpenListConfig = OpenListConfig{
	URL:      "",
	Port:     DefaultOpenListPort,
	DataPath: "", // 默认使用 AppDataPath/openlist
	Username: "",
	Password: "",
}

// OpenListTarget 仅包含决定实例身份的配置，外部服务忽略内置实例的端口和目录。
type OpenListTarget struct {
	URL      string
	Port     int
	DataPath string
}

func (c *Config) OpenListTarget() OpenListTarget {
	if c.OpenList.URL != "" {
		return OpenListTarget{URL: strings.TrimRight(c.OpenList.URL, "/")}
	}
	port := c.OpenList.Port
	if port == 0 {
		port = DefaultOpenListPort
	}
	dataPath := c.OpenList.DataPath
	if dataPath == "" {
		dataPath = filepath.Join(c.AppDataPath, "openlist")
	}
	return OpenListTarget{Port: port, DataPath: dataPath}
}

// UpdateConfig 自动更新配置
type UpdateConfig struct {
	// AutoCheck 是否启用自动检查更新（默认 true）
	AutoCheck bool `yaml:"auto_check" json:"auto_check"`
	// CheckIntervalHours 检查更新间隔（小时，默认 6）
	CheckIntervalHours int `yaml:"check_interval_hours" json:"check_interval_hours"`
	// AutoDownload 是否自动下载更新（默认 true）
	// false 时仅检查并通知，需用户手动触发下载
	AutoDownload bool `yaml:"auto_download" json:"auto_download"`
	// IncludePrerelease 是否包含预发布版本（默认 false）
	IncludePrerelease bool `yaml:"include_prerelease" json:"include_prerelease"`
}

var defaultUpdateConfig = UpdateConfig{
	AutoCheck:          true,
	CheckIntervalHours: 6,
	AutoDownload:       true,
	IncludePrerelease:  false,
}

// StreamPreference 流偏好配置
// 采用指针模式以区分"未设置"和"设置为零值"
type StreamPreference struct {
	Quality    *string            `yaml:"quality,omitempty" json:"quality,omitempty"`       // 清晰度偏好（如 "1080p", "原画"）
	Attributes *map[string]string `yaml:"attributes,omitempty" json:"attributes,omitempty"` // 平台特定属性（如 format, codec, cdn 等）
}

type ResolvedStreamPreference struct {
	Quality    string            `json:"quality"`
	Attributes map[string]string `json:"attributes"`
}

// OverridableConfig 包含可以在不同层级被覆盖的设置
type OverridableConfig struct {
	Interval             *int                  `yaml:"interval,omitempty" json:"interval,omitempty"`                             // 检测间隔(秒)
	OutPutPath           *string               `yaml:"out_put_path,omitempty" json:"out_put_path,omitempty"`                     // 输出路径
	FfmpegPath           *string               `yaml:"ffmpeg_path,omitempty" json:"ffmpeg_path,omitempty"`                       // FFmpeg可执行文件路径
	Log                  *Log                  `yaml:"log,omitempty" json:"log,omitempty"`                                       // 日志配置
	Feature              *Feature              `yaml:"feature,omitempty" json:"feature,omitempty"`                               // 功能特性配置
	OutputTmpl           *string               `yaml:"out_put_tmpl,omitempty" json:"out_put_tmpl,omitempty"`                     // 输出文件名模板
	VideoSplitStrategies *VideoSplitStrategies `yaml:"video_split_strategies,omitempty" json:"video_split_strategies,omitempty"` // 视频分割策略
	OnRecordFinished     *OnRecordFinished     `yaml:"on_record_finished,omitempty" json:"on_record_finished,omitempty"`         // 录制完成后的动作
	TimeoutInUs          *int                  `yaml:"timeout_in_us,omitempty" json:"timeout_in_us,omitempty"`                   // 超时设置(微秒)
	StreamPreference     *StreamPreference     `yaml:"stream_preference,omitempty" json:"stream_preference,omitempty"`           // 流偏好配置
	DanmakuEnable        *bool                 `yaml:"danmaku_enable,omitempty" json:"danmaku_enable,omitempty"`                 // 是否录制弹幕（支持哔哩哔哩、抖音、斗鱼、虎牙）
	Danmaku              *DanmakuConfig        `yaml:"danmaku,omitempty" json:"danmaku,omitempty"`                               // 弹幕录制参数
}

// PlatformConfig 包含平台特定的设置
type PlatformConfig struct {
	OverridableConfig    `yaml:",inline" json:",inline"`
	Name                 string `yaml:"name" json:"name"`                                                           // 平台中文名称
	MinAccessIntervalSec int    `yaml:"min_access_interval_sec,omitempty" json:"min_access_interval_sec,omitempty"` // 平台访问最小间隔(秒)，用于防风控
}

type Ntfy struct {
	Enable bool   `yaml:"enable"`
	URL    string `yaml:"URL"`
	Token  string `yaml:"token"`
	Tag    string `yaml:"tag"`
}

type Bark struct {
	Enable    bool   `yaml:"enable" json:"enable"`
	ServerURL string `yaml:"serverURL" json:"serverURL"` // Bark 服务器地址，默认 https://api.day.app
	DeviceKey string `yaml:"deviceKey" json:"deviceKey"` // 设备推送密钥
	Sound     string `yaml:"sound" json:"sound"`         // 推送铃声（可选）
	Group     string `yaml:"group" json:"group"`         // 通知分组（可选）
	Icon      string `yaml:"icon" json:"icon"`           // 自定义图标 URL（可选）
	Level     string `yaml:"level" json:"level"`         // 通知级别: active/timeSensitive/passive/critical
}

type WxPusher struct {
	Enable   bool     `yaml:"enable" json:"enable"`
	AppToken string   `yaml:"appToken" json:"appToken"` // 应用令牌（格式 AT_xxxx）
	UIDs     []string `yaml:"uids" json:"uids"`         // 接收者 UID 列表（格式 UID_xxxx）
}

// SoopLiveAuth 保存 Soop 自动登录用的账号密码。
// Password 标记 json:"-"：它只用于 YAML 落盘，绝不通过 /api/config 等 JSON 接口下发给浏览器。
// 写入走 PATCH /config 里对 updates map 的显式解析，读取走 /api/sooplive/auth 的状态接口与
// 设置页的 raw-config YAML，因此屏蔽 JSON 输出不影响面板保存与显示。
type SoopLiveAuth struct {
	Username string `yaml:"username,omitempty" json:"username,omitempty"`
	Password string `yaml:"password,omitempty" json:"-"`
}

// DouyuAuth 保存斗鱼 passport 域的长期凭证，用于通过 safeAuth 自动续期主站登录 cookie。
// LTP0 是数月有效的长期票据，主站 acf_* 登录 cookie 仅约 6 天有效，需定期用 LTP0 换新的。
// LTP0/DyDid 标记 json:"-"：它们只用于 YAML 落盘，绝不通过 /api/config 等 JSON 接口下发给浏览器
// （GET /api/config 直接序列化整个 Config，若保留 json tag 会把数月有效的长期凭证暴露给前端）。
type DouyuAuth struct {
	LTP0  string `yaml:"ltp0,omitempty" json:"-"`
	DyDid string `yaml:"dy_did,omitempty" json:"-"` // 可选，实测缺失也能发权
	// NextRefreshAt 是下次应续期的 Unix 秒时间戳（0 表示未知/立即续期）。
	// 后台 keeper 平时只做廉价时间比较，到点才真正发起 safeAuth 换票，避免无谓轮换。
	NextRefreshAt int64 `yaml:"next_refresh_at,omitempty" json:"next_refresh_at,omitempty"`
	// NeedRescan 标记"自动续期已因凭证失效而失败、已通知用户重新扫码"，用于去重：
	// 失效时只推送一次通知，续期成功或重新扫码后清除。
	NeedRescan bool `yaml:"need_rescan,omitempty" json:"need_rescan,omitempty"`
	// LastRenewSuccessAt 是上一次"拿到新鲜登录态"（自动续期成功或扫码登录成功）的 Unix 秒时间戳，
	// 0 表示该字段引入前从未成功过（此时不据其升级提醒）。
	// 用途：网络类失败默认只静默退避，但若距上次成功已超过主站 cookie 的整个有效期，
	// 说明"临时错误"实际已让登录态彻底过期，必须升级为失效提醒，否则会长期匿名录制却毫无提示。
	LastRenewSuccessAt int64 `yaml:"last_renew_success_at,omitempty" json:"last_renew_success_at,omitempty"`
}

// Gotify 推送通知配置
type Gotify struct {
	Enable    bool   `yaml:"enable" json:"enable"`
	ServerURL string `yaml:"serverURL" json:"serverURL"` // Gotify 服务器地址
	Token     string `yaml:"token" json:"token"`         // Gotify 应用 Token
	Priority  int    `yaml:"priority" json:"priority"`   // 消息优先级 (0-10，默认为 5)
}

// Config content all config info.
type Config struct {
	// 核心配置
	File    string `yaml:"-" json:"-"`
	RPC     RPC    `yaml:"rpc" json:"rpc"`
	Debug   bool   `yaml:"debug" json:"debug"`
	Version int64  `yaml:"-" json:"-"` // 内部版本号：不参与 YAML/JSON 序列化，仅用于乐观并发控制

	// 全局默认配置（非指针，提供默认值）
	Interval             int                  `yaml:"interval" json:"interval"`
	OutPutPath           string               `yaml:"out_put_path" json:"out_put_path"`
	FfmpegPath           string               `yaml:"ffmpeg_path" json:"ffmpeg_path"`
	Log                  Log                  `yaml:"log" json:"log"`
	Feature              Feature              `yaml:"feature" json:"feature"`
	OutputTmpl           string               `yaml:"out_put_tmpl" json:"out_put_tmpl"`
	VideoSplitStrategies VideoSplitStrategies `yaml:"video_split_strategies" json:"video_split_strategies"`
	OnRecordFinished     OnRecordFinished     `yaml:"on_record_finished" json:"on_record_finished"`
	TimeoutInUs          int                  `yaml:"timeout_in_us" json:"timeout_in_us"`
	DanmakuEnable        bool                 `yaml:"danmaku_enable" json:"danmaku_enable"`
	Danmaku              DanmakuConfig        `yaml:"danmaku" json:"danmaku"`

	// 迁移标记：弹幕 opacity 改为"文字不透明度"语义后，只在第一次加载时把遗留的
	// 旧默认值 128 升到 255；标记写入后 128 就是用户自己的选择，不再被动过。
	DanmakuOpacityMigrated bool `yaml:"danmaku_opacity_migrated,omitempty" json:"danmaku_opacity_migrated,omitempty"`

	// 流偏好配置 - 两套系统并存
	StreamPreference StreamPreference `yaml:"stream_preference,omitempty" json:"stream_preference,omitempty"` // 新版（渐进迁移中）

	// 直播间列表
	LiveRooms []LiveRoom `yaml:"live_rooms" json:"live_rooms"`

	// Cookies 配置
	Cookies map[string]string `yaml:"cookies" json:"cookies"`

	// SoopLive 账号配置
	SoopLiveAuth SoopLiveAuth `yaml:"sooplive_auth,omitempty" json:"sooplive_auth,omitempty"`

	// 斗鱼长期凭证配置（用于主站 cookie 自动续期）
	DouyuAuth DouyuAuth `yaml:"douyu_auth,omitempty" json:"douyu_auth,omitempty"`

	// 通知服务配置
	Notify Notify `yaml:"notify" json:"notify"`

	// 数据目录配置
	AppDataPath        string `yaml:"app_data_path" json:"app_data_path"`
	ReadOnlyToolFolder string `yaml:"read_only_tool_folder" json:"read_only_tool_folder"` // 只读工具目录
	ToolRootFolder     string `yaml:"tool_root_folder" json:"tool_root_folder"`           // 可写工具目录

	// 任务队列配置
	TaskQueue TaskQueue `yaml:"task_queue" json:"task_queue"`

	// 代理配置
	Proxy Proxy `yaml:"proxy" json:"proxy"`

	// OpenList 配置
	OpenList OpenListConfig `yaml:"openlist" json:"openlist"`

	// 自动更新配置
	Update UpdateConfig `yaml:"update" json:"update"`

	// 平台特定配置（层级覆盖，使用 OverridableConfig 中的指针模式）
	PlatformConfigs map[string]PlatformConfig `yaml:"platform_configs,omitempty" json:"platform_configs,omitempty"`

	// 内部缓存
	liveRoomIndexCache map[string]int `json:"-"`
}

// 使用 atomic.Value 存放当前配置指针，避免并发读写造成 data race
var config atomic.Value // stores *Config

// 单独的 Debug 原子标志，便于高频读取（例如日志、子进程输出过滤）
var currentDebug atomic.Bool

// 序列化所有 Update 操作，避免并发更新造成的丢写问题
var updateMu sync.Mutex

// 当期望版本与实际版本不一致时返回的错误
var ErrConfigVersionConflict = errors.New("config version conflict")

// AfterUpdateCallback 配置更新后的回调函数类型
// old 为更新前的配置（可能为 nil），newCfg 为更新后的配置
type AfterUpdateCallback func(old, newCfg *Config)

// afterUpdateCallbacks 配置更新后的回调列表
var (
	afterUpdateCallbacks []AfterUpdateCallback
	afterUpdateMu        sync.RWMutex
)

// RegisterAfterUpdate 注册配置更新后的回调
// 回调在配置更新并持久化完成后同步执行，此时已释放 updateMu 锁
func RegisterAfterUpdate(cb AfterUpdateCallback) {
	afterUpdateMu.Lock()
	defer afterUpdateMu.Unlock()
	afterUpdateCallbacks = append(afterUpdateCallbacks, cb)
}

// fireAfterUpdate 触发所有配置更新回调
func fireAfterUpdate(old, newCfg *Config) {
	afterUpdateMu.RLock()
	callbacks := make([]AfterUpdateCallback, len(afterUpdateCallbacks))
	copy(callbacks, afterUpdateCallbacks)
	afterUpdateMu.RUnlock()

	for _, cb := range callbacks {
		cb(old, newCfg)
	}
}

func SetCurrentConfig(cfg *Config) {
	if cfg == nil {
		// 存储 nil 以保持行为一致
		config.Store((*Config)(nil))
		currentDebug.Store(false)
		return
	}
	config.Store(cfg)
	currentDebug.Store(cfg.Debug)
	// 配置更新时同步平台访问频率限制器
	cfg.syncPlatformRateLimits()
}

func GetCurrentConfig() *Config {
	v := config.Load()
	if v == nil {
		return nil
	}
	return v.(*Config)
}

// IsDebug 提供并发安全、低开销的 Debug 值读取
func IsDebug() bool {
	return currentDebug.Load()
}

// Update 采用“复制-更新-原子替换”模式安全更新全局配置，并持久化到文件。
// 传入的 mutator 只能对函数参数 c 进行修改，不要持有 c 的指针做异步修改。
// 返回更新后的新配置快照。
func Update(mutator func(c *Config) error) (*Config, error) {
	return updateImpl(mutator, true)
}

// UpdateTransient 与 Update 类似，但不进行文件持久化，仅更新内存配置。
func UpdateTransient(mutator func(c *Config) error) (*Config, error) {
	return updateImpl(mutator, false)
}

func updateImpl(mutator func(c *Config) error, persist bool) (*Config, error) {
	var oldCfg, newCfg *Config
	var updateErr error

	func() {
		updateMu.Lock()
		defer updateMu.Unlock()
		oldCfg = GetCurrentConfig()
		// 若当前尚未设置配置，则以默认配置为基础
		var base *Config
		if oldCfg == nil {
			base = NewConfig()
		} else {
			base = CloneConfigShallow(oldCfg)
		}
		if err := mutator(base); err != nil {
			updateErr = err
			return
		}
		// 维护派生字段
		base.RefreshLiveRoomIndexCache()
		// 版本号自增
		if oldCfg == nil {
			base.Version = 1
		} else {
			base.Version = oldCfg.Version + 1
		}
		newCfg = base

		// 持久化在锁内执行，保证内存与磁盘一致性
		if persist && newCfg.File != "" {
			if err := newCfg.Marshal(); err != nil {
				updateErr = fmt.Errorf("failed to save config: %w", err)
				return
			}
		}
		SetCurrentConfig(newCfg)
	}()

	if updateErr != nil {
		return nil, updateErr
	}
	if newCfg == nil {
		return nil, errors.New("config update failed")
	}

	fireAfterUpdate(oldCfg, newCfg)
	return newCfg, nil
}

// UpdateCAS 使用期望版本进行乐观并发控制，版本不匹配则返回 ErrConfigVersionConflict
// 默认为持久化更新
func UpdateCAS(expectedVersion int64, mutator func(c *Config) error) (*Config, error) {
	return updateCASImpl(expectedVersion, mutator, true)
}

func updateCASImpl(expectedVersion int64, mutator func(c *Config) error, persist bool) (*Config, error) {
	var oldCfg, newCfg *Config
	var updateErr error

	func() {
		updateMu.Lock()
		defer updateMu.Unlock()
		oldCfg = GetCurrentConfig()
		// 校验版本
		var curVersion int64
		if oldCfg != nil {
			curVersion = oldCfg.Version
		}
		if curVersion != expectedVersion {
			updateErr = ErrConfigVersionConflict
			return
		}
		// 克隆并修改
		var base *Config
		if oldCfg == nil {
			base = NewConfig()
		} else {
			base = CloneConfigShallow(oldCfg)
		}
		if err := mutator(base); err != nil {
			updateErr = err
			return
		}
		base.RefreshLiveRoomIndexCache()
		base.Version = expectedVersion + 1
		newCfg = base

		// 持久化在锁内执行，保证内存与磁盘一致性
		if persist && newCfg.File != "" {
			if err := newCfg.Marshal(); err != nil {
				updateErr = fmt.Errorf("failed to save config: %w", err)
				return
			}
		}
		SetCurrentConfig(newCfg)
	}()

	if updateErr != nil {
		return nil, updateErr
	}

	fireAfterUpdate(oldCfg, newCfg)
	return newCfg, nil
}

// UpdateWithRetry 在读取-修改-提交之间做乐观锁重试，避免调用方自行实现重试逻辑
// maxRetries 为最大重试次数（不含首次尝试），backoff 为两次冲突之间的等待时间
// 默认持久化
func UpdateWithRetry(mutator func(c *Config) error, maxRetries int, backoff time.Duration) (*Config, error) {
	return updateWithRetryImpl(mutator, maxRetries, backoff, true)
}

// UpdateWithRetryTransient 同 UpdateWithRetry，但仅更新内存
func UpdateWithRetryTransient(mutator func(c *Config) error, maxRetries int, backoff time.Duration) (*Config, error) {
	return updateWithRetryImpl(mutator, maxRetries, backoff, false)
}

func updateWithRetryImpl(mutator func(c *Config) error, maxRetries int, backoff time.Duration, persist bool) (*Config, error) {
	for attempt := 0; ; attempt++ {
		snapshot := GetCurrentConfig()
		var ver int64
		if snapshot != nil {
			ver = snapshot.Version
		}
		cfg, err := updateCASImpl(ver, mutator, persist)
		if err == nil {
			return cfg, nil
		}
		if !errors.Is(err, ErrConfigVersionConflict) {
			return nil, err
		}
		if attempt >= maxRetries {
			return nil, err
		}
		time.Sleep(backoff)
	}
}

// MustUpdate 与 Update 类似，但发生错误时会 panic。
func MustUpdate(mutator func(c *Config)) *Config {
	cfg, err := Update(func(c *Config) error { mutator(c); return nil })
	if err != nil {
		panic(err)
	}
	return cfg
}

// SetDebug 原子更新 Debug 标志。
func SetDebug(v bool) (*Config, error) {
	return UpdateWithRetry(func(c *Config) error { c.Debug = v; return nil }, 3, 10*time.Millisecond)
}

// SetCookie 设置某个 host 的 Cookie。host 会先归一为标准域名，避免别名写入后房间取不到。
func SetCookie(host, cookie string) (*Config, error) {
	host = NormalizeCookieHost(host)
	return UpdateWithRetry(func(c *Config) error {
		if c.Cookies == nil {
			c.Cookies = make(map[string]string)
		}
		if strings.TrimSpace(cookie) == "" {
			delete(c.Cookies, host)
			return nil
		}
		c.Cookies[host] = cookie
		return nil
	}, 3, 10*time.Millisecond)
}

func SetCookies(hostCookies map[string]string) (*Config, error) {
	normalized := make(map[string]string, len(hostCookies))
	for host, cookie := range hostCookies {
		std := NormalizeCookieHost(host)
		// 同一批里别名与标准键并存时以标准键为准，不能由 map 遍历顺序决定谁生效
		if std != host {
			if _, ok := hostCookies[std]; ok {
				continue
			}
		}
		normalized[std] = cookie
	}
	return UpdateWithRetry(func(c *Config) error {
		if c.Cookies == nil {
			c.Cookies = make(map[string]string)
		}
		for host, cookie := range normalized {
			if strings.TrimSpace(cookie) == "" {
				delete(c.Cookies, host)
				continue
			}
			c.Cookies[host] = cookie
		}
		return nil
	}, 3, 10*time.Millisecond)
}

// AppendLiveRoom 追加一个 LiveRoom。
func AppendLiveRoom(room LiveRoom) (*Config, error) {
	return UpdateWithRetry(func(c *Config) error {
		c.LiveRooms = append(c.LiveRooms, room)
		return nil
	}, 3, 10*time.Millisecond)
}

// AppendLiveRoomTransient 追加一个 LiveRoom（仅更新内存，不持久化）。
func AppendLiveRoomTransient(room LiveRoom) (*Config, error) {
	return UpdateWithRetryTransient(func(c *Config) error {
		c.LiveRooms = append(c.LiveRooms, room)
		return nil
	}, 3, 10*time.Millisecond)
}

// RemoveLiveRoomByUrl 从配置中移除指定 URL 的房间
func RemoveLiveRoomByUrl(url string) (*Config, error) {
	return UpdateWithRetry(func(c *Config) error {
		if len(c.LiveRooms) == 0 {
			return nil
		}
		out := c.LiveRooms[:0]
		for _, r := range c.LiveRooms {
			if r.Url != url {
				out = append(out, r)
			}
		}
		c.LiveRooms = out
		return nil
	}, 3, 10*time.Millisecond)
}

// SetLiveRoomListening 设置指定 URL 的房间监听状态
func SetLiveRoomListening(url string, listening bool) (*Config, error) {
	return UpdateWithRetry(func(c *Config) error {
		if room, err := c.GetLiveRoomByUrl(url); err == nil {
			room.IsListening = listening
		}
		return nil
	}, 3, 10*time.Millisecond)
}

// SetLiveRoomId 设置指定 URL 的房间的 LiveId
// LiveId 不持久化，因此使用 Transient 更新
func SetLiveRoomId(url string, id types.LiveID) (*Config, error) {
	return UpdateWithRetryTransient(func(c *Config) error {
		if room, err := c.GetLiveRoomByUrl(url); err == nil {
			room.LiveId = id
		}
		return nil
	}, 3, 10*time.Millisecond)
}

// Persist 将当前内存中的配置持久化到磁盘。
// 用于批量 Transient 更新后统一刷盘的场景。
func Persist() error {
	updateMu.Lock()
	defer updateMu.Unlock()
	cfg := GetCurrentConfig()
	if cfg == nil {
		return errors.New("config not initialized")
	}
	return cfg.Marshal()
}

type LiveRoom struct {
	Url         string       `yaml:"url" json:"url"`
	IsListening bool         `yaml:"is_listening" json:"is_listening"`
	LiveId      types.LiveID `yaml:"-" json:"live_id,omitempty"`
	Pinned      bool         `yaml:"pinned,omitempty" json:"pinned,omitempty"`
	Quality     int          `yaml:"quality,omitempty" json:"quality,omitempty"`
	AudioOnly   bool         `yaml:"audio_only,omitempty" json:"audio_only,omitempty"`
	NickName    string       `yaml:"nick_name,omitempty" json:"nick_name,omitempty"`
	SchemeUrl   string       `yaml:"scheme" json:"scheme,omitempty"`
	NotifyOnly  bool         `yaml:"notify_only,omitempty" json:"notify_only,omitempty"` // 仅开播提醒，不自动录制

	// 房间级可覆盖配置
	OverridableConfig `yaml:",inline" json:",inline"` // 房间级配置覆盖
}

type liveRoomAlias LiveRoom

// allow both string and LiveRoom format in config
func (l *LiveRoom) UnmarshalYAML(unmarshal func(any) error) error {
	liveRoomAlias := liveRoomAlias{
		IsListening: true,
	}
	if err := unmarshal(&liveRoomAlias); err != nil {
		var url string
		if err = unmarshal(&url); err != nil {
			return err
		}
		liveRoomAlias.Url = url
	}
	*l = LiveRoom(liveRoomAlias)

	return nil
}

func NewLiveRoomsWithStrings(strings []string) []LiveRoom {
	if len(strings) == 0 {
		return make([]LiveRoom, 0, 4)
	}
	liveRooms := make([]LiveRoom, len(strings))
	for index, url := range strings {
		liveRooms[index].Url = url
		liveRooms[index].IsListening = true
		liveRooms[index].Quality = 0
	}
	return liveRooms
}

var defaultConfig = Config{
	RPC:        defaultRPC,
	Debug:      false,
	Interval:   30,
	OutPutPath: "./",
	FfmpegPath: "",
	Log: Log{
		OutPutFolder: "./",
		SaveLastLog:  true,
		SaveEveryLog: false,
		RotateDays:   7,
	},
	Feature: Feature{
		UseNativeFlvParser:         false,
		RemoveSymbolOtherCharacter: false,
	},
	LiveRooms:          []LiveRoom{},
	File:               "",
	liveRoomIndexCache: map[string]int{},
	VideoSplitStrategies: VideoSplitStrategies{
		OnRoomNameChanged: false,
	},
	OnRecordFinished: OnRecordFinished{
		ConvertToMp4:          false,
		DeleteFlvAfterConvert: false,
		FixFlvAtFirst:         true,
		SaveCover:             false,
		CloudUpload: CloudUpload{
			Enable:            false,
			StorageName:       "",
			UploadPathTmpl:    "/录播归档/{{ .Platform }}/{{ .HostName }}/{{ .FileName }}",
			DeleteAfterUpload: false,
		},
		UploadTiming:        UploadTimingAfterProcess,
		BurnSubtitles:       false,
		BurnSubtitlesCodec:  "libx264",
		BurnSubtitlesCrf:    "18",
		BurnSubtitlesPreset: "medium",
		BurnDeleteAss:       false,
		BurnDeleteSource:    false,
	},
	TimeoutInUs: 60000000,
	Danmaku:     defaultDanmakuConfig,
	Notify: Notify{
		SendRecordingSummary: false,
		Telegram: Telegram{
			Enable:           false,
			WithNotification: true,
			BotToken:         "",
			ChatID:           "",
		},
		Email: Email{
			Enable:         false,
			SMTPHost:       "smtp.qq.com",
			SMTPPort:       465,
			SenderEmail:    "",
			SenderPassword: "",
			RecipientEmail: "",
		},
		Ntfy: Ntfy{
			Enable: false,
			URL:    "",
			Token:  "",
			Tag:    "",
		},
		Bark: Bark{
			Enable:    false,
			ServerURL: "https://api.day.app",
			Group:     "bililive-go",
		},
		WxPusher: WxPusher{
			Enable:   false,
			AppToken: "",
			UIDs:     []string{},
		},
		Gotify: Gotify{
			Enable:    false,
			ServerURL: "",
			Token:     "",
			Priority:  5,
		},
	},
	AppDataPath:        "",
	ReadOnlyToolFolder: "",
	ToolRootFolder:     "",
	TaskQueue:          defaultTaskQueue,

	Proxy:           defaultProxy,
	OpenList:        defaultOpenListConfig,
	Update:          defaultUpdateConfig,
	PlatformConfigs: map[string]PlatformConfig{},
}

func NewConfig() *Config {
	config := defaultConfig
	config.liveRoomIndexCache = map[string]int{}
	config.PlatformConfigs = map[string]PlatformConfig{}
	newConfigPostProcess(&config)
	return &config
}

func newConfigPostProcess(c *Config) {
	// 若运行在容器内，且未显式指定只读工具目录，则设置为容器内预置目录
	if isInContainer() && strings.TrimSpace(c.ReadOnlyToolFolder) == "" {
		c.ReadOnlyToolFolder = "/opt/bililive/tools"
	}
	if c.AppDataPath == "" {
		c.AppDataPath = filepath.Join(c.OutPutPath, ".appdata")
	}
	// NewConfig() 是把包级 defaultConfig 按值拷贝出来的，弹幕指针字段仍指向默认值；
	// 换成独立副本后，任何一份运行时配置改值都不会回写到默认值上。
	c.Danmaku.clonePointerFields()
	// 透明度语义升级只做一次：靠"值等于 128"来识别旧配置是站不住的——新版面板的
	// 取值范围本就包含 128，用户明确选了 128 也会被当成老配置升回 255。
	// 标记一旦写盘就不再迁移，之后 128 按用户意图原样保留。
	if !c.DanmakuOpacityMigrated {
		migrateDanmakuOpacity(&c.Danmaku)
		for key := range c.PlatformConfigs {
			pc := c.PlatformConfigs[key]
			migrateDanmakuOpacity(pc.Danmaku)
			c.PlatformConfigs[key] = pc
		}
		for i := range c.LiveRooms {
			migrateDanmakuOpacity(c.LiveRooms[i].Danmaku)
		}
		c.DanmakuOpacityMigrated = true
	}
	// 规范化手动编辑配置写入的别名域名房间（如 m.douyu.com → www.douyu.com），
	// 保证 cookies/平台配置按统一 host 命中。LiveId 是不持久化的瞬时字段（yaml:"-"），
	// 加载阶段恒为空，改写 URL 不会与任何已缓存的 LiveId 失配。
	for i := range c.LiveRooms {
		c.LiveRooms[i].Url = NormalizeLiveRoomUrl(c.LiveRooms[i].Url)
	}
	// 规范化后同一房间的不同写法（m.douyu.com/1 与 www.douyu.com/1；live_web_rid query 形态与长链）
	// 会变成完全相同的 URL。老版本存量条目 + 升级后经 UI 正常添加的条目就会各占一行，
	// 加载不去重则同一房间建出两个 Live、开播双录。合并策略：保留第一条，
	// is_listening 任一为真即为真，notify_only 全部为真才为真（宁可多录，不漏录），
	// 其余房间级设置按 mergeDuplicatedRoom 补齐——整条丢弃会把用户在重复条目上单独配的
	// 原画/输出目录/转 mp4 无声抹掉，并随本次加载写回磁盘（重启也回不来）。
	if len(c.LiveRooms) > 1 {
		seen := make(map[string]int, len(c.LiveRooms))
		deduped := c.LiveRooms[:0]
		for _, room := range c.LiveRooms {
			if idx, ok := seen[room.Url]; ok {
				adopted, conflicted := mergeDuplicatedRoom(&deduped[idx], room)
				fmt.Fprintf(os.Stderr, "[Config] 检测到规范化后重复的房间 %s，已合并到先线条目（补齐 %s；冲突保留先条 %s）\n",
					room.Url, joinOrNone(adopted), joinOrNone(conflicted))
				continue
			}
			seen[room.Url] = len(deduped)
			deduped = append(deduped, room)
		}
		c.LiveRooms = deduped
	}
	// cookies 的 host key 同样归一：房间 URL 归一后按标准 host 查 cookie，
	// 手工编辑时写的 douyu.com / m.douyu.com 必须能对上，否则登录态静默失效。
	c.Cookies = normalizeCookieHostKeys(c.Cookies)
	// LTP0 只该存在 DouyuAuth.LTP0 一处：它是扫码那一刻由 passport 域下发的数月有效期长期凭证，
	// 混进 Cookies 就会跟着 cookie 串一起从 /api/config 的 JSON 和"设置明文"的 YAML 两个出口漏出去。
	// 这里是加载侧的总闸（NewConfig / NewConfigWithBytes 都经过它，"设置明文"保存也先经后者解析），
	// 但 Marshal 并不调用本函数，运行期往 Cookies 里写值的入口仍须各自剔除，见 DropCookieFields 调用处。
	stripCookieFields(c.Cookies, "LTP0")
}

// mergeDuplicatedRoom 把去重时被丢弃的条目 dropped 合并进保留条目 keep，
// 返回"从丢弃条目补齐到保留条目的字段"与"两边都设置、只能保留先条的字段"。
//
// 为什么必须逐字段合而不是整条丢弃：房间 URL 规范化后，同一个房间的历史写法（m.douyu.com/1）
// 和新写法（www.douyu.com/1）会并成一条，而用户很可能把画质、输出目录、转 mp4 这类设置配在
// 后一条上。整条丢弃会把这些值无声清零，并随本次加载一起写回磁盘，重启也回不来。
// 口径：先线条目为准，只在它"没设置"（零值 / 指针为 nil）时用后线条目的值补齐。
func mergeDuplicatedRoom(keep *LiveRoom, dropped LiveRoom) (adopted, conflicted []string) {
	if dropped.IsListening {
		keep.IsListening = true
	}
	if !dropped.NotifyOnly {
		keep.NotifyOnly = false
	}
	// 值类型字段：零值即"这条写法没设置"
	mergeRoomValue("pinned", &keep.Pinned, dropped.Pinned, &adopted, &conflicted)
	mergeRoomValue("quality", &keep.Quality, dropped.Quality, &adopted, &conflicted)
	mergeRoomValue("audio_only", &keep.AudioOnly, dropped.AudioOnly, &adopted, &conflicted)
	mergeRoomValue("nick_name", &keep.NickName, dropped.NickName, &adopted, &conflicted)
	mergeRoomValue("scheme", &keep.SchemeUrl, dropped.SchemeUrl, &adopted, &conflicted)
	// 房间级覆盖项全部是指针，nil 即未设置；两边都设置时只能保住先条（比指针不比内容）
	mergeRoomPtr("interval", &keep.Interval, dropped.Interval, &adopted, &conflicted)
	mergeRoomPtr("out_put_path", &keep.OutPutPath, dropped.OutPutPath, &adopted, &conflicted)
	mergeRoomPtr("ffmpeg_path", &keep.FfmpegPath, dropped.FfmpegPath, &adopted, &conflicted)
	mergeRoomPtr("log", &keep.Log, dropped.Log, &adopted, &conflicted)
	mergeRoomPtr("feature", &keep.Feature, dropped.Feature, &adopted, &conflicted)
	mergeRoomPtr("out_put_tmpl", &keep.OutputTmpl, dropped.OutputTmpl, &adopted, &conflicted)
	mergeRoomPtr("video_split_strategies", &keep.VideoSplitStrategies, dropped.VideoSplitStrategies, &adopted, &conflicted)
	mergeRoomPtr("on_record_finished", &keep.OnRecordFinished, dropped.OnRecordFinished, &adopted, &conflicted)
	mergeRoomPtr("timeout_in_us", &keep.TimeoutInUs, dropped.TimeoutInUs, &adopted, &conflicted)
	mergeRoomPtr("stream_preference", &keep.StreamPreference, dropped.StreamPreference, &adopted, &conflicted)
	mergeRoomPtr("danmaku_enable", &keep.DanmakuEnable, dropped.DanmakuEnable, &adopted, &conflicted)
	mergeRoomPtr("danmaku", &keep.Danmaku, dropped.Danmaku, &adopted, &conflicted)
	return adopted, conflicted
}

// mergeRoomValue 保留条目该字段为未设置（零值）时采用丢弃条目的值；两边都设置且不同记为冲突。
func mergeRoomValue[T comparable](name string, dst *T, src T, adopted, conflicted *[]string) {
	var zero T
	switch {
	case *dst == zero && src != zero:
		*dst = src
		*adopted = append(*adopted, name)
	case *dst != src && src != zero:
		*conflicted = append(*conflicted, name)
	}
}

// mergeRoomPtr 同 mergeRoomValue，用于房间级覆盖里的指针字段。
func mergeRoomPtr[T any](name string, dst **T, src *T, adopted, conflicted *[]string) {
	switch {
	case *dst == nil && src != nil:
		*dst = src
		*adopted = append(*adopted, name)
	case *dst != nil && src != nil && *dst != src:
		*conflicted = append(*conflicted, name)
	}
}

func joinOrNone(names []string) string {
	if len(names) == 0 {
		return "无"
	}
	return strings.Join(names, ",")
}

// configMinimal 是配置文件的最小子集，仅包含 launcher 决策所需的字段。
// 使用独立的小结构体而非完整 Config，确保即使完整配置格式在版本间发生不兼容变更，
// launcher 检查阶段仍能正常工作（Docker 不停机升级的关键保障）。
type configMinimal struct {
	AppDataPath string `yaml:"app_data_path"`
	OutPutPath  string `yaml:"out_put_path"`
}

// ReadAppDataPathFromFile 从配置文件中仅解析 app_data_path 字段。
// 使用最小结构体解析，不受完整配置结构体变更的影响。
// 若 app_data_path 为空，则按照 Config 的默认逻辑回退到 out_put_path/.appdata。
func ReadAppDataPathFromFile(file string) (string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	var minimal configMinimal
	// 即使配置文件中有未知字段或类型不兼容的字段，
	// yaml.Unmarshal 也只会解析 minimal 中定义的字段，不会报错
	if err := yaml.Unmarshal(b, &minimal); err != nil {
		return "", err
	}
	if minimal.AppDataPath != "" {
		return minimal.AppDataPath, nil
	}
	if minimal.OutPutPath != "" {
		return filepath.Join(minimal.OutPutPath, ".appdata"), nil
	}
	return "", nil
}

// Verify will return an error when this config has problem.
func (c *Config) Verify() error {
	if c == nil {
		return fmt.Errorf("配置不存在")
	}
	if err := c.RPC.verify(); err != nil {
		return err
	}
	if c.Interval <= 0 {
		return fmt.Errorf("检测间隔必须大于 0")
	}
	if _, err := os.Stat(c.OutPutPath); err != nil {
		return fmt.Errorf(`输出路径 "%s" 不存在`, c.OutPutPath)
	}
	if err := c.VideoSplitStrategies.Validate(); err != nil {
		return err
	}
	if !c.RPC.Enable && len(c.LiveRooms) == 0 {
		return fmt.Errorf("RPC 服务已禁用且未配置直播间，程序无任务可执行")
	}

	// 验证平台配置
	if err := c.ValidatePlatformConfigs(); err != nil {
		return err
	}

	for _, room := range c.LiveRooms {
		if room.VideoSplitStrategies != nil {
			if err := room.VideoSplitStrategies.Validate(); err != nil {
				return fmt.Errorf("直播间 '%s': 分片策略无效: %w", room.Url, err)
			}
		}
	}

	// 验证弹幕配置
	if err := c.Danmaku.Validate(); err != nil {
		return fmt.Errorf("弹幕配置无效: %w", err)
	}

	// 验证 OpenList 配置
	if err := c.OpenList.NormalizeURL(); err != nil {
		return err
	}
	if c.OnRecordFinished.CloudUpload.Enable {
		if c.OpenList.URL == "" && (c.OpenList.Port < 0 || c.OpenList.Port > 65535) {
			return fmt.Errorf("OpenList 端口必须在 0-65535 之间")
		}
		if c.OnRecordFinished.CloudUpload.StorageName == "" {
			return fmt.Errorf("启用云上传时必须配置存储名称")
		}
	}

	return nil
}

// todo remove this function
func (c *Config) RefreshLiveRoomIndexCache() {
	for index, room := range c.LiveRooms {
		c.liveRoomIndexCache[room.Url] = index
	}
}

func (c *Config) GetLiveRoomByUrl(url string) (*LiveRoom, error) {
	// 配置快照是不可变的：所有写操作都走 Update 的“复制-修改-原子替换”路径，
	// 并在替换前调用 RefreshLiveRoomIndexCache 维护索引缓存。因此这里只做只读查找，
	// 绝不在共享快照上写 map/切片，否则会与其它 goroutine 的读发生并发读写，
	// 触发 Go 运行时的 fatal error（concurrent map read and map write）。
	if room, err := c.getLiveRoomByUrlImpl(url); err == nil {
		return room, nil
	}
	// 索引缓存未命中时回退到只读线性扫描，作为兜底（例如未经 Refresh 的手工构造配置）。
	for i := range c.LiveRooms {
		if c.LiveRooms[i].Url == url {
			return &c.LiveRooms[i], nil
		}
	}
	return nil, errors.New("room " + url + " doesn't exist.")
}

func (c Config) getLiveRoomByUrlImpl(url string) (*LiveRoom, error) {
	if index, ok := c.liveRoomIndexCache[url]; ok {
		if index >= 0 && index < len(c.LiveRooms) && c.LiveRooms[index].Url == url {
			return &c.LiveRooms[index], nil
		}
	}
	return nil, errors.New("room " + url + " doesn't exist.")
}

func NewConfigWithBytes(b []byte) (*Config, error) {
	config := defaultConfig
	// defaultConfig 是包级变量，按值拷贝后 liveRoomIndexCache 仍指向同一张 map：
	// 不换新 map 的话，下面 RefreshLiveRoomIndexCache 会直接改写全局默认配置的缓存，
	// 让所有配置实例共享一张被并发读写的 map。
	config.liveRoomIndexCache = map[string]int{}
	// 见 clonePointerFields：不先把弹幕的指针字段换成独立副本，本次 YAML 会顺着
	// 包级默认值的指针写进去，永久污染全局默认配置。
	config.Danmaku.clonePointerFields()
	if err := yaml.Unmarshal(b, &config); err != nil {
		return nil, err
	}

	// 确保映射在向后兼容时被初始化
	if config.PlatformConfigs == nil {
		config.PlatformConfigs = map[string]PlatformConfig{}
	}

	config.RefreshLiveRoomIndexCache()
	newConfigPostProcess(&config)
	if err := config.OpenList.NormalizeURL(); err != nil {
		return nil, err
	}
	// 在配置加载时同步平台访问频率限制器
	config.syncPlatformRateLimits()
	return &config, nil
}

// NormalizeURL 规范化 OpenList 服务地址，空地址表示使用内置实例。
func (c *OpenListConfig) NormalizeURL() error {
	c.URL = strings.TrimSpace(c.URL)
	if c.URL == "" {
		return nil
	}
	parsedURL, err := url.Parse(c.URL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") ||
		parsedURL.Hostname() == "" || parsedURL.User != nil || strings.ContainsAny(c.URL, "?#") {
		return fmt.Errorf("OpenList URL 必须是有效的 HTTP 或 HTTPS 地址，且不能包含用户信息、查询参数或片段")
	}
	c.URL = strings.TrimRight(parsedURL.String(), "/")
	return nil
}

func NewConfigWithFile(file string) (*Config, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		// 进行权限诊断，提供更详细的错误信息
		diag := DiagnoseFilePermission(file)
		diagInfo := diag.FormatError()
		if diagInfo != "" {
			return nil, fmt.Errorf("can`t open file: %s%s", file, diagInfo)
		}
		return nil, fmt.Errorf("can`t open file: %s", file)
	}
	config, err := NewConfigWithBytes(b)
	if err != nil {
		return nil, err
	}
	config.File = file
	// 可能会修改配置文件（添加缺失字段等），保存回去
	if err := config.Marshal(); err != nil {
		return nil, err
	}
	return config, nil
}

func (c *Config) Marshal() error {
	if c.File == "" {
		return errors.New("config path not set")
	}

	// 1. 将当前配置结构体序列化为新 Node
	var newNode yaml.Node
	// 我们先序列化为字节，然后反序列化为 Node，因为 yaml.Marshal 返回字节。
	// 另外也可以使用 Encoder，但 Unmarshal 更容易获得干净的 Node 树。
	tempBytes, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal(tempBytes, &newNode); err != nil {
		return err
	}

	// 2. 注入硬编码的注释
	DecorateConfigNode(&newNode)

	// 3. 将 Node 序列化回字节
	// 使用 Encoder 以设置缩进为 2 空格
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(&newNode); err != nil {
		return err
	}

	// 配置文件里必然存着各平台登录 cookie 与斗鱼长期票据：先写同目录临时文件再 rename 替换。
	// 直接 os.WriteFile 覆盖时，进程中途被杀或磁盘写满会在 config.yml 上留下半截 YAML，
	// 下次启动连房间和登录态都读不出来；0600 也只有在新建时生效，故显式 Chmod。
	return c.writeFileAtomically(buf.Bytes())
}

// writeFileAtomically 把 data 以仅属主可读写的方式写入 c.File：优先原子替换，
// 只有在"原子替换这个动作本身不可用"时才回退为原地写。
//
// 必须有回退：Docker 用 -v ./config.yml:/app/config.yml 单文件挂载（K8s ConfigMap 的
// subPath 同理）时，挂载点是跨设备的固定 inode，temp+rename 会 EXDEV/EBUSY 失败；
// 而 Marshal 在启动路径上（NewConfigWithFile 会补写缺失字段），失败即 os.Exit(1)，
// 等于让原本能正常跑的部署方式直接起不来。原地写就是本功能之前的行为，不会更差。
//
// 但只有 rename/建临时文件失败才允许回退：若数据写到一半就失败（典型是磁盘满），
// 原地写会先把 config.yml 截断成 0 字节再失败，留下一份读不出来的配置。
func (c *Config) writeFileAtomically(data []byte) error {
	dir := filepath.Dir(c.File)
	tmp, err := os.CreateTemp(dir, ".bililive-config-*.tmp")
	if err != nil {
		return c.writeInPlace(data)
	}
	tmpName := tmp.Name()
	if err := writeAndSync(tmp, data); err != nil {
		os.Remove(tmpName)
		return err
	}
	// 权限要在改名前设：新文件默认带 0600，但 umask/已存在的临时文件都可能让它更宽
	if err := os.Chmod(tmpName, 0600); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, c.File); err != nil {
		os.Remove(tmpName)
		return c.writeInPlace(data)
	}
	return nil
}

// writeAndSync 写入并落盘后关闭（rename 只保证目录项原子替换，数据本身仍需 sync）
func writeAndSync(f *os.File, data []byte) error {
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// writeInPlace 原地覆盖写入 c.File，同样保证 0600 与落盘
func (c *Config) writeInPlace(data []byte) error {
	f, err := os.OpenFile(c.File, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if err := writeAndSync(f, data); err != nil {
		return err
	}
	// 已存在的文件不会被 OpenFile 的 perm 改动权限，需显式收紧
	return os.Chmod(c.File, 0600)
}

func (c Config) GetFilePath() (string, error) {
	if c.File == "" {
		return "", errors.New("config path not set")
	}
	return c.File, nil
}

// CloneConfigShallow 返回 Config 的浅克隆，并对常见可变字段做拷贝，便于进行“复制-更新-原子替换”以避免并发数据竞争。
// 注意：该函数不会深拷贝嵌套结构中的所有指针字段，请根据需要扩展。
// Config 结构体中还有其他复杂类型（如 RPC、Log、Feature、VideoSplitStrategies、OnRecordFinished、Notify 等嵌套结构体），
// 这些结构体目前仅包含字符串和基本类型，浅拷贝足够。但如果将来这些结构体中添加了指针或切片字段，需要更新克隆逻辑。
func CloneConfigShallow(src *Config) *Config {
	if src == nil {
		return nil
	}
	cp := *src // 先按值复制（浅拷贝）
	// 切片拷贝
	if src.LiveRooms != nil {
		cp.LiveRooms = make([]LiveRoom, len(src.LiveRooms))
		copy(cp.LiveRooms, src.LiveRooms)
	}
	// map 拷贝
	if src.Cookies != nil {
		cp.Cookies = make(map[string]string, len(src.Cookies))
		for k, v := range src.Cookies {
			cp.Cookies[k] = v
		}
	}
	// PlatformConfigs 拷贝
	if src.PlatformConfigs != nil {
		cp.PlatformConfigs = make(map[string]PlatformConfig, len(src.PlatformConfigs))
		for k, v := range src.PlatformConfigs {
			cp.PlatformConfigs[k] = v
		}
	}
	// liveRoomIndexCache 拷贝，避免刷新索引时影响旧快照
	if src.liveRoomIndexCache != nil {
		cp.liveRoomIndexCache = make(map[string]int, len(src.liveRoomIndexCache))
		for k, v := range src.liveRoomIndexCache {
			cp.liveRoomIndexCache[k] = v
		}
	} else {
		cp.liveRoomIndexCache = map[string]int{}
	}
	return &cp
}

// LogSecretMask 是调试日志中代替凭证原文的占位符
const LogSecretMask = "__BILILIVE_SECRET_HIDDEN__"

// CloneForLog 返回 cfg 的副本，其中所有凭证类字段被替换为占位符，仅用于日志输出。
// 启动时的 debug 配置转储会把整个 Config 以 %+v 写入日志文件，而日志经常随问题反馈一起上传，
// 因此站点的 cookie（含斗鱼 acf_auth）、LTP0 长期票据、通知服务的 token/密码都不能原样落盘。
// 只替换"值"，键与是否配置仍然可见，排障时仍能判断某项有没有配。
func CloneForLog(cfg *Config) *Config {
	if cfg == nil {
		return nil
	}
	cp := CloneConfigShallow(cfg)
	for host := range cp.Cookies {
		cp.Cookies[host] = LogSecretMask
	}
	if cp.DouyuAuth.LTP0 != "" {
		cp.DouyuAuth.LTP0 = LogSecretMask
	}
	if cp.DouyuAuth.DyDid != "" {
		cp.DouyuAuth.DyDid = LogSecretMask
	}
	if cp.SoopLiveAuth.Password != "" {
		cp.SoopLiveAuth.Password = LogSecretMask
	}
	if cp.Notify.Telegram.BotToken != "" {
		cp.Notify.Telegram.BotToken = LogSecretMask
	}
	if cp.Notify.Email.SenderPassword != "" {
		cp.Notify.Email.SenderPassword = LogSecretMask
	}
	if cp.Notify.Ntfy.Token != "" {
		cp.Notify.Ntfy.Token = LogSecretMask
	}
	if cp.Notify.Bark.DeviceKey != "" {
		cp.Notify.Bark.DeviceKey = LogSecretMask
	}
	if cp.Notify.WxPusher.AppToken != "" {
		cp.Notify.WxPusher.AppToken = LogSecretMask
	}
	if cp.Notify.Gotify.Token != "" {
		cp.Notify.Gotify.Token = LogSecretMask
	}
	if cp.OpenList.Password != "" {
		cp.OpenList.Password = LogSecretMask
	}
	if cp.OpenList.Token != "" {
		cp.OpenList.Token = LogSecretMask
	}
	// 代理 URL 常内嵌账号密码（http://user:pass@host），同样按凭证处理
	cp.Proxy.URL = maskProxyURL(cp.Proxy.URL)
	cp.Proxy.InfoProxy = maskProxyEntryForLog(cp.Proxy.InfoProxy)
	cp.Proxy.DownloadProxy = maskProxyEntryForLog(cp.Proxy.DownloadProxy)
	return cp
}

func maskProxyEntryForLog(entry *ProxyEntry) *ProxyEntry {
	if entry == nil || entry.URL == "" {
		return entry
	}
	// 必须换新对象：CloneConfigShallow 是浅拷贝，改写指针会污染当前配置
	cp := *entry
	cp.URL = maskProxyURL(entry.URL)
	return &cp
}

// maskProxyURL 隐藏代理 URL 中的用户名密码，保留 scheme 与 host 以便确认代理是否配置正确
func maskProxyURL(rawURL string) string {
	if rawURL == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.User == nil {
		return rawURL
	}
	if _, hasPwd := u.User.Password(); hasPwd {
		u.User = url.UserPassword(u.User.Username(), LogSecretMask)
	} else {
		u.User = url.User(u.User.Username())
	}
	return u.String()
}

// ResolveConfigForRoom 为指定房间解析最终的配置值
// 通过合并 全局 -> 平台 -> 房间 级别的配置
func (c *Config) ResolveConfigForRoom(room *LiveRoom, platformName string) ResolvedConfig {
	resolved := ResolvedConfig{
		StreamPreference:     c.StreamPreference,
		Interval:             c.Interval,
		OutPutPath:           c.OutPutPath,
		FfmpegPath:           c.FfmpegPath,
		Log:                  c.Log,
		Feature:              c.Feature,
		OutputTmpl:           c.OutputTmpl,
		VideoSplitStrategies: c.VideoSplitStrategies,
		OnRecordFinished:     c.OnRecordFinished,
		TimeoutInUs:          c.TimeoutInUs,
		DanmakuEnable:        c.DanmakuEnable,
		Danmaku:              c.Danmaku,
	}

	// 应用平台级覆盖
	if platformConfig, exists := c.PlatformConfigs[platformName]; exists {
		resolved.applyOverrides(&platformConfig.OverridableConfig)
	}

	// 应用房间级覆盖
	resolved.applyOverrides(&room.OverridableConfig)

	return resolved
}

// GetPlatformMinAccessInterval 返回指定平台的最小访问间隔
// 强制最小值为 1 秒，不允许无限制高频访问
func (c *Config) GetPlatformMinAccessInterval(platformName string) int {
	minInterval := 1 // 默认最小间隔为 1 秒
	if platformConfig, exists := c.PlatformConfigs[platformName]; exists {
		if platformConfig.MinAccessIntervalSec >= 1 {
			return platformConfig.MinAccessIntervalSec
		}
	}
	return minInterval
}

// syncPlatformRateLimits 同步平台访问频率限制到全局限制器
func (c *Config) syncPlatformRateLimits() {
	rateLimiter := ratelimit.GetGlobalRateLimiter()
	currentLimits := rateLimiter.GetAllPlatformLimits()
	desiredLimits := make(map[string]int)

	// 显式平台配置即使当前没有房间也要保留，便于随后添加房间时立即生效。
	for platformKey := range c.PlatformConfigs {
		if platformKey != "" {
			desiredLimits[platformKey] = c.GetPlatformMinAccessInterval(platformKey)
		}
	}

	// 所有已配置房间的平台都必须至少应用默认 1 秒限制。
	// SetLiveRoomId 等配置更新也会调用本方法，不能只同步 platform_configs：否则启动代码
	// 刚设置的默认限制会在第一个房间写入 LiveId 时被删除，异步初始化便会形成请求风暴。
	for _, room := range c.LiveRooms {
		platformKey := GetPlatformKeyFromUrl(room.Url)
		if platformKey != "" {
			desiredLimits[platformKey] = c.GetPlatformMinAccessInterval(platformKey)
		}
	}

	for platformKey, intervalSec := range desiredLimits {
		rateLimiter.SetPlatformLimit(platformKey, intervalSec)
		delete(currentLimits, platformKey)
	}

	// 清除配置中已经不存在的平台限制。
	for platformKey := range currentLimits {
		rateLimiter.RemovePlatformLimit(platformKey)
	}
}

// ResolvedConfig 包含房间的最终解析配置值
type ResolvedConfig struct {
	Interval             int                  `json:"interval"`
	OutPutPath           string               `json:"out_put_path"`
	FfmpegPath           string               `json:"ffmpeg_path"`
	Log                  Log                  `json:"log"`
	Feature              Feature              `json:"feature"`
	OutputTmpl           string               `json:"out_put_tmpl"`
	VideoSplitStrategies VideoSplitStrategies `json:"video_split_strategies"`
	OnRecordFinished     OnRecordFinished     `json:"on_record_finished"`
	TimeoutInUs          int                  `json:"timeout_in_us"`
	StreamPreference     StreamPreference     `json:"stream_preference"`
	DanmakuEnable        bool                 `json:"danmaku_enable"`
	Danmaku              DanmakuConfig        `json:"danmaku"`
}

// applyOverrides 将可覆盖配置中的非空值应用到解析配置中
func (r *ResolvedConfig) applyOverrides(override *OverridableConfig) {
	if override.Interval != nil {
		r.Interval = *override.Interval
	}
	if override.OutPutPath != nil {
		r.OutPutPath = *override.OutPutPath
	}
	if override.FfmpegPath != nil {
		r.FfmpegPath = *override.FfmpegPath
	}
	if override.Log != nil {
		r.Log = *override.Log
	}
	if override.Feature != nil {
		r.Feature = *override.Feature
	}
	if override.OutputTmpl != nil {
		r.OutputTmpl = *override.OutputTmpl
	}
	if override.VideoSplitStrategies != nil {
		r.VideoSplitStrategies = *override.VideoSplitStrategies
	}
	if override.OnRecordFinished != nil {
		r.OnRecordFinished = *override.OnRecordFinished
	}
	if override.TimeoutInUs != nil {
		r.TimeoutInUs = *override.TimeoutInUs
	}
	if override.StreamPreference != nil {
		r.StreamPreference = *MergeStreamPreference(&r.StreamPreference, override.StreamPreference)
	}
	if override.DanmakuEnable != nil {
		r.DanmakuEnable = *override.DanmakuEnable
	}
	if override.Danmaku != nil {
		r.Danmaku = mergeDanmakuConfig(&r.Danmaku, override.Danmaku)
	}
}

// roomUrlHostAliases 房间 URL 的 host 别名表：把移动端/备用入口域名统一为平台标准域名，
// 使 cookies、平台层级配置、房间查找等所有按 host 索引的链路只需认一个 key。
var roomUrlHostAliases = map[string]string{
	"m.douyu.com": "www.douyu.com",
	// 斗鱼只注册了 www 域名的 builder，裸域房间必须在入库前归一，否则 "not support this url"；
	// 归一后 cookie host key 也与斗鱼登录/续期使用的 www.douyu.com 对齐。
	"douyu.com": "www.douyu.com",
}

// NormalizeCookieHost 把 Cookies 的 host key 归一为平台标准域名（douyu.com / m.douyu.com → www.douyu.com），
// 与房间 URL 共用同一张别名表，使"按 host 取 cookie"的链路只认一个 key。
func NormalizeCookieHost(host string) string {
	if std, ok := roomUrlHostAliases[host]; ok {
		return std
	}
	return host
}

// normalizeCookieHostKeys 归一并合并 Cookies 的 host key。
// 手工编辑配置时常写裸域或移动端域名，键不归一则房间按标准 host 查不到登录 cookie——
// 既不报错也不显示在面板上，只是静默退回匿名录制（斗鱼约 5 分钟被切断一次）。
// 先按 host 排序再写入：标准键的值优先于别名键（不被别名反向覆盖），且结果与 map 遍历顺序无关，
// 否则每次加载都会把 config.yml 里的 cookie 条目重排一遍，产生无意义的配置 diff。
func normalizeCookieHostKeys(cookies map[string]string) map[string]string {
	if len(cookies) == 0 {
		return cookies
	}
	hosts := make([]string, 0, len(cookies))
	for host := range cookies {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	out := make(map[string]string, len(cookies))
	// 第一遍：非别名键原样保留。标准键是权威来源，不能被指向它的别名覆盖。
	for _, host := range hosts {
		if _, isAlias := roomUrlHostAliases[host]; isAlias {
			continue
		}
		out[host] = cookies[host]
	}
	// 第二遍：别名键只在标准键缺失或为空时补位。
	// 若按字典序单趟写入，"douyu.com" 排在 "www.douyu.com" 之前，
	// 一条空值的裸域条目会先占位、再把标准键的有效 cookie 挤掉，登录态反而被归一动作弄丢。
	for _, host := range hosts {
		std, isAlias := roomUrlHostAliases[host]
		if !isAlias || strings.TrimSpace(out[std]) != "" {
			continue
		}
		out[std] = cookies[host]
	}
	return out
}

// ParseCookieFields 把 "k1=v1; k2=v2" 形式的 cookie 串解析为字段 map。
func ParseCookieFields(s string) map[string]string {
	m := make(map[string]string)
	for _, item := range strings.Split(s, ";") {
		item = strings.TrimSpace(item)
		if k, v, ok := strings.Cut(item, "="); ok && k != "" {
			m[k] = v
		}
	}
	return m
}

// MergeCookieFields 用新字段覆盖旧 cookie 串中的同名字段，保留其余字段。
// 输出按字段名排序：map 遍历顺序随机，不排序会让每次续期都把 config.yml 里的 cookie 整行重排。
func MergeCookieFields(old string, newFields map[string]string) string {
	merged := ParseCookieFields(old)
	for k, v := range newFields {
		merged[k] = v
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+merged[k])
	}
	return strings.Join(parts, "; ")
}

// DropCookieFields 从 cookie 串中剔除指定字段，其余字段保持原样输出（按名排序，避免配置 diff 抖动）。
func DropCookieFields(cookie string, names ...string) string {
	fields := ParseCookieFields(cookie)
	for _, n := range names {
		delete(fields, n)
	}
	if len(fields) == 0 {
		return ""
	}
	return MergeCookieFields("", fields)
}

// stripCookieFields 从 Cookies 每一项的值中剔除指定字段（如数月有效期的长期票据 LTP0）。
// 只重写真正命中该字段的条目：其余 cookie 串保持用户原样，避免被重排后产生无意义的配置 diff。
func stripCookieFields(cookies map[string]string, names ...string) {
	for host, value := range cookies {
		fields := ParseCookieFields(value)
		hit := false
		for _, n := range names {
			if _, ok := fields[n]; ok {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		cookies[host] = DropCookieFields(value, names...)
	}
}

// NormalizeLiveRoomUrl 将房间 URL 中命中的别名 host 替换为标准 host（如 m.douyu.com → www.douyu.com）。
// 解析失败或 host 不在别名表时原样返回。
func NormalizeLiveRoomUrl(urlStr string) string {
	u, err := url.Parse(urlStr)
	if err != nil {
		return urlStr
	}
	if std, ok := roomUrlHostAliases[u.Host]; ok {
		u.Host = std
		return u.String()
	}
	// 抖音直播首页分享出的 query 形态链接（如 live.douyin.com/?live_web_rid=xxx）path 为空，
	// btools 从 path 取房间号会拿不到 → 房间信息请求必然失败，规范化为长链 https://live.douyin.com/<web_rid>。
	// 只信任 live_web_rid（账号级稳定 web_rid），不用 room_id（可能是固化场次的真实 roomId）。
	if u.Host == "live.douyin.com" && strings.Trim(u.Path, "/") == "" {
		if rid := u.Query().Get("live_web_rid"); isAllDigits(rid) {
			return "https://live.douyin.com/" + rid
		}
	}
	return urlStr
}

// isAllDigits 判断 s 是否非空且全部为 ASCII 数字。
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// PlatformKeyDouyin 抖音的平台键。抖音的直播间解析依赖本地 bililive-tools 服务，
// 需要在若干处按平台键做就绪判断，因此单独导出常量避免散落的字符串字面量。
const PlatformKeyDouyin = "douyin"

// PlatformKeyM3U8 自定义 M3U8 直播流的平台键。
const PlatformKeyM3U8 = "m3u8"

// GetPlatformKeyFromUrl 从URL中提取平台键，用于配置查找
func GetPlatformKeyFromUrl(urlStr string) string {
	u, err := url.Parse(urlStr)
	if err != nil {
		return ""
	}

	// 将域名映射到一致的平台键
	domainToPlatformMap := map[string]string{
		"live.bilibili.com":   "bilibili",
		"live.douyin.com":     "douyin",
		"v.douyin.com":        "douyin",
		"www.douyu.com":       "douyu",
		"www.huya.com":        "huya",
		"live.kuaishou.com":   "kuaishou",
		"www.yy.com":          "yy",
		"live.acfun.cn":       "acfun",
		"www.lang.live":       "lang",
		"fm.missevan.com":     "missevan",
		"www.openrec.tv":      "openrec",
		"weibo.com":           "weibolive",
		"live.weibo.com":      "weibolive",
		"www.xiaohongshu.com": "xiaohongshu",
		"xhslink.com":         "xiaohongshu",
		"www.yizhibo.com":     "yizhibo",
		"www.hongdoufm.com":   "hongdoufm",
		"live.kilakila.cn":    "hongdoufm",
		"www.zhanqi.tv":       "zhanqi",
		"cc.163.com":          "cc",
		"www.twitch.tv":       "twitch",
		"egame.qq.com":        "qq",
		"www.huajiao.com":     "huajiao",
		"play.sooplive.com":   "sooplive",
	}

	if platform, exists := domainToPlatformMap[u.Host]; exists {
		return platform
	}

	// 未命中已知平台域名时，若为 HTTP(S) 的 .m3u8 直链则归类到自定义 M3U8 平台
	scheme := strings.ToLower(u.Scheme)
	if (scheme == "http" || scheme == "https") && u.Host != "" && strings.HasSuffix(strings.ToLower(u.Path), ".m3u8") {
		return PlatformKeyM3U8
	}

	// 备用方案：使用主机名
	return u.Host
}

// GetEffectiveConfigForRoom 返回房间的有效配置
func (c *Config) GetEffectiveConfigForRoom(roomUrl string) ResolvedConfig {
	platformKey := GetPlatformKeyFromUrl(roomUrl)
	room, err := c.GetLiveRoomByUrl(roomUrl)
	if err != nil {
		// 如果未找到房间，创建最小房间用于解析
		room = &LiveRoom{Url: roomUrl}
	}
	return c.ResolveConfigForRoom(room, platformKey)
}

// ValidatePlatformConfigs 验证平台配置的一致性
func (c *Config) ValidatePlatformConfigs() error {
	for platformKey, platformConfig := range c.PlatformConfigs {
		if platformConfig.VideoSplitStrategies != nil {
			if err := platformConfig.VideoSplitStrategies.Validate(); err != nil {
				return fmt.Errorf("平台 '%s': 分片策略无效: %w", platformKey, err)
			}
		}
		// 验证间隔值
		if platformConfig.Interval != nil && *platformConfig.Interval <= 0 {
			return fmt.Errorf("平台 '%s': 检测间隔必须大于 0", platformKey)
		}

		// 验证最小访问间隔
		if platformConfig.MinAccessIntervalSec < 0 {
			return fmt.Errorf("平台 '%s': 最小访问间隔不能为负数", platformKey)
		}

		// 验证路径（如果指定）
		if platformConfig.OutPutPath != nil {
			if _, err := os.Stat(*platformConfig.OutPutPath); os.IsNotExist(err) {
				return fmt.Errorf("平台 '%s': 输出路径 '%s' 不存在", platformKey, *platformConfig.OutPutPath)
			}
		}

		// 验证弹幕配置（如果指定）
		if platformConfig.Danmaku != nil {
			if err := platformConfig.Danmaku.ValidateWithPlatform(platformKey); err != nil {
				return fmt.Errorf("平台 '%s': 弹幕配置无效: %w", platformKey, err)
			}
		}
	}
	return nil
}

package recording

import (
	"fmt"
	"mime/multipart"
)

// UploadAudioValidation 是音频文件上传的校验结果。
type UploadAudioValidation struct {
	ContentType     string
	Extension       string
	DurationSeconds int
}

// ValidateUploadAudioFile 复用录音模块既有的音频格式嗅探与时长解析能力，
// 供新版 EMR 上传录音入口使用（不改变老接口行为）。
//
// 限制：mp3/wav/m4a；payload ≤ maxBytes（传 0 表示不在这里检查大小）；时长 2–20 分钟。
func ValidateUploadAudioFile(fileHeader *multipart.FileHeader, payload []byte, maxBytes int64) (*UploadAudioValidation, error) {
	if fileHeader == nil {
		return nil, fmt.Errorf("请上传音频文件")
	}
	if len(payload) == 0 {
		return nil, fmt.Errorf("请上传音频文件")
	}
	if maxBytes > 0 && int64(len(payload)) > maxBytes {
		return nil, fmt.Errorf("文件过大，请上传 100MB 以内录音")
	}
	declaredContentType, ext, err := validateTrialUploadFileHeader(fileHeader)
	if err != nil {
		return nil, err
	}
	contentType, err := validateTrialUploadPayload(ext, declaredContentType, payload)
	if err != nil {
		return nil, err
	}
	durationSeconds, err := detectTrialAudioDurationSeconds(ext, payload)
	if err != nil {
		return nil, err
	}
	if durationSeconds < trialUploadMinDurationSeconds {
		return nil, fmt.Errorf("录音时间过短，预计无法充分分析出有效内容。请更换一段大于等于 2 分钟且小于等于 20 分钟的录音后再试。")
	}
	if durationSeconds > trialUploadMaxDurationSeconds {
		return nil, fmt.Errorf("录音时长超出标准。请更换一段大于等于 2 分钟且小于等于 20 分钟的录音后再试。")
	}
	return &UploadAudioValidation{ContentType: contentType, Extension: ext, DurationSeconds: durationSeconds}, nil
}

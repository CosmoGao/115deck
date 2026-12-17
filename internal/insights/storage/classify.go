package storage

import (
	"strings"
	"time"
)

var canonicalCategories = []string{
	CategoryVideo,
	CategoryAudio,
	CategoryImage,
	CategoryArchive,
	CategoryDocument,
	CategoryDiskImage,
	CategoryOther,
}

var categoryOrder = map[string]int{
	CategoryVideo:     0,
	CategoryAudio:     1,
	CategoryImage:     2,
	CategoryArchive:   3,
	CategoryDocument:  4,
	CategoryDiskImage: 5,
	CategoryOther:     6,
}

var extToCategory = map[string]string{
	// video
	"mp4": CategoryVideo, "mkv": CategoryVideo, "avi": CategoryVideo, "mov": CategoryVideo,
	"wmv": CategoryVideo, "flv": CategoryVideo, "ts": CategoryVideo, "m2ts": CategoryVideo,
	"mts": CategoryVideo, "webm": CategoryVideo, "m4v": CategoryVideo, "mpg": CategoryVideo,
	"mpeg": CategoryVideo, "rmvb": CategoryVideo, "rm": CategoryVideo, "3gp": CategoryVideo,
	"vob": CategoryVideo, "ogv": CategoryVideo, "f4v": CategoryVideo, "asf": CategoryVideo,
	"divx": CategoryVideo, "iso_bd": CategoryVideo,

	// audio
	"mp3": CategoryAudio, "flac": CategoryAudio, "wav": CategoryAudio, "aac": CategoryAudio,
	"m4a": CategoryAudio, "ogg": CategoryAudio, "oga": CategoryAudio, "opus": CategoryAudio,
	"ape": CategoryAudio, "dsf": CategoryAudio, "dff": CategoryAudio, "wma": CategoryAudio,
	"aiff": CategoryAudio, "aif": CategoryAudio, "alac": CategoryAudio, "wv": CategoryAudio,
	"ac3": CategoryAudio, "dts": CategoryAudio, "mka": CategoryAudio, "mid": CategoryAudio,
	"midi": CategoryAudio,

	// image
	"jpg": CategoryImage, "jpeg": CategoryImage, "png": CategoryImage, "webp": CategoryImage,
	"heic": CategoryImage, "heif": CategoryImage, "avif": CategoryImage, "raw": CategoryImage,
	"cr2": CategoryImage, "cr3": CategoryImage, "nef": CategoryImage, "arw": CategoryImage,
	"dng": CategoryImage, "orf": CategoryImage, "rw2": CategoryImage, "raf": CategoryImage,
	"pef": CategoryImage, "srw": CategoryImage, "gif": CategoryImage, "bmp": CategoryImage,
	"tiff": CategoryImage, "tif": CategoryImage, "svg": CategoryImage, "ico": CategoryImage,
	"psd": CategoryImage, "jp2": CategoryImage,

	// archive
	"zip": CategoryArchive, "rar": CategoryArchive, "7z": CategoryArchive, "tar": CategoryArchive,
	"gz": CategoryArchive, "tgz": CategoryArchive, "bz2": CategoryArchive, "tbz2": CategoryArchive,
	"xz": CategoryArchive, "txz": CategoryArchive, "zst": CategoryArchive, "lz4": CategoryArchive,
	"lzma": CategoryArchive, "cab": CategoryArchive, "cbz": CategoryArchive, "cbr": CategoryArchive,
	"apk": CategoryArchive, "ipa": CategoryArchive,

	// document
	"pdf": CategoryDocument, "doc": CategoryDocument, "docx": CategoryDocument, "xls": CategoryDocument,
	"xlsx": CategoryDocument, "ppt": CategoryDocument, "pptx": CategoryDocument, "md": CategoryDocument,
	"markdown": CategoryDocument, "txt": CategoryDocument, "epub": CategoryDocument, "mobi": CategoryDocument,
	"azw3": CategoryDocument, "csv": CategoryDocument, "tsv": CategoryDocument, "rtf": CategoryDocument,
	"odt": CategoryDocument, "ods": CategoryDocument, "odp": CategoryDocument, "pages": CategoryDocument,
	"numbers": CategoryDocument, "key": CategoryDocument, "json": CategoryDocument, "xml": CategoryDocument,
	"yaml": CategoryDocument, "yml": CategoryDocument, "html": CategoryDocument, "htm": CategoryDocument,
	"srt": CategoryDocument, "ass": CategoryDocument, "vtt": CategoryDocument, "nfo": CategoryDocument,
	"log": CategoryDocument,

	// disk_image
	"iso": CategoryDiskImage, "dmg": CategoryDiskImage, "img": CategoryDiskImage, "vmdk": CategoryDiskImage,
	"qcow2": CategoryDiskImage, "vhd": CategoryDiskImage, "vhdx": CategoryDiskImage, "vdi": CategoryDiskImage,
	"ova": CategoryDiskImage, "ovf": CategoryDiskImage, "nrg": CategoryDiskImage, "mdf": CategoryDiskImage,
	"cue": CategoryDiskImage, "bin": CategoryDiskImage,
}

type tempBucketDef struct {
	bucket string
	label  string
}

var orderedTempBuckets = []tempBucketDef{
	{bucket: BucketHot30d, label: "30 天内"},
	{bucket: BucketWarm90d, label: "30–90 天"},
	{bucket: BucketCool1y, label: "90 天–1 年"},
	{bucket: BucketCold3y, label: "1–3 年"},
	{bucket: BucketArchive3yPlus, label: "3 年以上"},
	{bucket: BucketUnknown, label: "未知时间"},
}

const (
	dayDuration      = 24 * time.Hour
	hot30dThreshold  = 30 * dayDuration
	warm90dThreshold = 90 * dayDuration
	cool1yThreshold  = 365 * dayDuration
	cold3yThreshold  = 3 * 365 * dayDuration
)

// ClassifyExtension 从文件名提取规范化小写扩展名（不含前导点；无扩展名返回 ""）并映射至 7 大类别。
func ClassifyExtension(filename string) (ext string, category string) {
	base := filename
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	dot := strings.LastIndexByte(base, '.')
	if dot <= 0 || dot == len(base)-1 {
		return "", CategoryOther
	}
	ext = strings.ToLower(strings.TrimSpace(base[dot+1:]))
	if ext == "" {
		return "", CategoryOther
	}
	if cat, ok := extToCategory[ext]; ok {
		return ext, cat
	}
	return ext, CategoryOther
}

// ClassifyTemperature 根据文件修改时间与参考时间将其划入 6 档有序冷热桶之一。
func ClassifyTemperature(updatedAt *time.Time, now time.Time) string {
	if updatedAt == nil || updatedAt.IsZero() || updatedAt.Unix() <= 0 {
		return BucketUnknown
	}
	age := now.UTC().Sub(updatedAt.UTC())
	switch {
	case age <= hot30dThreshold:
		return BucketHot30d
	case age <= warm90dThreshold:
		return BucketWarm90d
	case age <= cool1yThreshold:
		return BucketCool1y
	case age <= cold3yThreshold:
		return BucketCold3y
	default:
		return BucketArchive3yPlus
	}
}

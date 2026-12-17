package naming

import (
	"fmt"
	"sort"
	"strings"
)

const (
	fixScriptContentType = "text/x-shellscript; charset=utf-8"
	fixScriptWarningText = "115Deck 坚持源盘只读零写入：本脚本不会由容器自动执行。请下载并在宿主机人工核对后运行；脚本默认处于 --dry-run 预演模式，仅在显式传入 --apply 时才会执行重命名，且每条操作均含防覆盖冲突保护。"
)

// POSIXSingleQuote 对任意字符串执行严格的 POSIX sh 单引号转义（将 ' 替换为 '\”），
// 彻底免疫空格、$()、反引号、双引号、!、环境变量展开与换行符注入。
func POSIXSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// GenerateFixScript 基于本地体检批次与可修复条目生成安全 POSIX Shell 修复脚本。
// 严格校验：
// 1. 仅允许 source_type == "local"（云端快照明确返回 ErrFixScriptLocalOnly）；
// 2. 不硬编码宿主机绝对路径（由宿主机用户经 --root 传入）；
// 3. 默认 DRY_RUN=1 预演模式，仅显式传 --apply 才执行 mv -n --；
// 4. 全部路径采用 POSIX 单引号转义并按路径深度倒序排列，逐条检测源缺失与目标冲突防覆盖。
func GenerateFixScript(run AuditRun, items []AuditItem) (*FixScript, error) {
	if run.SourceType != SourceTypeLocal {
		return nil, ErrFixScriptLocalOnly
	}

	ops := make([]FixOperation, 0, len(items))
	seenSrc := make(map[string]struct{}, len(items))
	for _, it := range items {
		if !it.Fixable || it.ProposedRelPath == "" || it.ProposedRelPath == it.RelPath {
			continue
		}
		if !isSafeRelativePath(it.RelPath) || !isSafeRelativePath(it.ProposedRelPath) {
			continue
		}
		if _, dup := seenSrc[it.RelPath]; dup {
			continue
		}
		seenSrc[it.RelPath] = struct{}{}
		ops = append(ops, FixOperation{
			RelPath:         it.RelPath,
			ProposedRelPath: it.ProposedRelPath,
			IsDir:           it.IsDir,
			Depth:           pathDepth(it.RelPath),
			RuleCodes:       append([]string(nil), it.RuleCodes...),
		})
	}

	// 按路径深度倒序排列：先重命名最深层子文件/子目录，再重命名父目录，
	// 保证嵌套目录与内部文件同时违规时全部成功重命名而不丢失父路径。
	sort.Slice(ops, func(i, j int) bool {
		if ops[i].Depth != ops[j].Depth {
			return ops[i].Depth > ops[j].Depth
		}
		if ops[i].IsDir != ops[j].IsDir {
			return !ops[i].IsDir // 同深度先文件后目录
		}
		return ops[i].RelPath < ops[j].RelPath
	})

	runIDLabel := sanitizeScriptID(run.ID)
	filename := fmt.Sprintf("115deck-naming-fix-%s.sh", runIDLabel)

	var sb strings.Builder
	sb.WriteString("#!/bin/sh\n")
	sb.WriteString("set -eu\n\n")
	sb.WriteString("# 115Deck 命名兼容性只读修复脚本（由用户在宿主机人工核对后执行）\n")
	sb.WriteString(fmt.Sprintf("# Audit Run ID: %s\n", runIDLabel))
	sb.WriteString(fmt.Sprintf("# Planned Operations: %d (ordered deepest-first)\n", len(ops)))
	sb.WriteString("# 默认 --dry-run 预演模式，绝不修改任何文件；显式传入 --apply 才会执行重命名。\n")
	sb.WriteString("# 示例：sh ")
	sb.WriteString(filename)
	sb.WriteString(" --root /path/to/your/source-dir\n")
	sb.WriteString("# 确认无误后执行：sh ")
	sb.WriteString(filename)
	sb.WriteString(" --root /path/to/your/source-dir --apply\n\n")

	sb.WriteString("DRY_RUN=1\n")
	sb.WriteString("SOURCE_ROOT=\"${SOURCE_ROOT:-}\"\n\n")

	sb.WriteString("usage() {\n")
	sb.WriteString("    printf 'Usage: %s --root <source_dir> [--dry-run | --apply]\\n' \"$0\"\n")
	sb.WriteString("    printf '  --root <dir>   宿主机本地源目录路径（必填，也可通过环境变量 SOURCE_ROOT 传入）\\n'\n")
	sb.WriteString("    printf '  --dry-run      仅预演拟执行的重命名计划，不修改任何文件（默认）\\n'\n")
	sb.WriteString("    printf '  --apply        实际执行重命名（逐条检测目标已存在并防覆盖跳过）\\n'\n")
	sb.WriteString("}\n\n")

	sb.WriteString("while [ $# -gt 0 ]; do\n")
	sb.WriteString("    case \"$1\" in\n")
	sb.WriteString("        --dry-run)\n")
	sb.WriteString("            DRY_RUN=1\n")
	sb.WriteString("            shift\n")
	sb.WriteString("            ;;\n")
	sb.WriteString("        --apply)\n")
	sb.WriteString("            DRY_RUN=0\n")
	sb.WriteString("            shift\n")
	sb.WriteString("            ;;\n")
	sb.WriteString("        --root)\n")
	sb.WriteString("            if [ $# -lt 2 ]; then\n")
	sb.WriteString("                printf 'Error: --root requires a directory argument\\n' >&2\n")
	sb.WriteString("                usage >&2\n")
	sb.WriteString("                exit 2\n")
	sb.WriteString("            fi\n")
	sb.WriteString("            SOURCE_ROOT=\"$2\"\n")
	sb.WriteString("            shift 2\n")
	sb.WriteString("            ;;\n")
	sb.WriteString("        --root=*)\n")
	sb.WriteString("            SOURCE_ROOT=\"${1#--root=}\"\n")
	sb.WriteString("            shift\n")
	sb.WriteString("            ;;\n")
	sb.WriteString("        -h|--help)\n")
	sb.WriteString("            usage\n")
	sb.WriteString("            exit 0\n")
	sb.WriteString("            ;;\n")
	sb.WriteString("        *)\n")
	sb.WriteString("            printf 'Error: unknown argument: %s\\n' \"$1\" >&2\n")
	sb.WriteString("            usage >&2\n")
	sb.WriteString("            exit 2\n")
	sb.WriteString("            ;;\n")
	sb.WriteString("    esac\n")
	sb.WriteString("done\n\n")

	sb.WriteString("if [ -z \"$SOURCE_ROOT\" ]; then\n")
	sb.WriteString("    printf 'Error: please specify --root <source_dir> (or set SOURCE_ROOT)\\n' >&2\n")
	sb.WriteString("    usage >&2\n")
	sb.WriteString("    exit 1\n")
	sb.WriteString("fi\n\n")

	sb.WriteString("if [ ! -d \"$SOURCE_ROOT\" ]; then\n")
	sb.WriteString("    printf 'Error: source root does not exist or is not a directory: %s\\n' \"$SOURCE_ROOT\" >&2\n")
	sb.WriteString("    exit 1\n")
	sb.WriteString("fi\n\n")

	sb.WriteString("# 去除根路径末尾多余斜杠（保留单独的 /）\n")
	sb.WriteString("while [ \"$SOURCE_ROOT\" != \"/\" ] && [ \"${SOURCE_ROOT%/}\" != \"$SOURCE_ROOT\" ]; do\n")
	sb.WriteString("    SOURCE_ROOT=\"${SOURCE_ROOT%/}\"\n")
	sb.WriteString("done\n\n")

	sb.WriteString("PLANNED=0\n")
	sb.WriteString("APPLIED=0\n")
	sb.WriteString("SKIPPED_CONFLICT=0\n")
	sb.WriteString("SKIPPED_MISSING=0\n\n")

	sb.WriteString("if [ \"$DRY_RUN\" -eq 1 ]; then\n")
	sb.WriteString("    MODE_LABEL='dry-run'\n")
	sb.WriteString("else\n")
	sb.WriteString("    MODE_LABEL='apply'\n")
	sb.WriteString("fi\n\n")

	sb.WriteString("do_rename() {\n")
	sb.WriteString("    REL_SRC=\"$1\"\n")
	sb.WriteString("    REL_DST=\"$2\"\n")
	sb.WriteString("    if [ \"$SOURCE_ROOT\" = \"/\" ]; then\n")
	sb.WriteString("        SRC=\"/${REL_SRC}\"\n")
	sb.WriteString("        DST=\"/${REL_DST}\"\n")
	sb.WriteString("    else\n")
	sb.WriteString("        SRC=\"${SOURCE_ROOT}/${REL_SRC}\"\n")
	sb.WriteString("        DST=\"${SOURCE_ROOT}/${REL_DST}\"\n")
	sb.WriteString("    fi\n")
	sb.WriteString("    PLANNED=$((PLANNED + 1))\n\n")
	sb.WriteString("    if [ ! -e \"$SRC\" ] && [ ! -L \"$SRC\" ]; then\n")
	sb.WriteString("        SKIPPED_MISSING=$((SKIPPED_MISSING + 1))\n")
	sb.WriteString("        printf '[SKIP:MISSING] %s\\n' \"$REL_SRC\"\n")
	sb.WriteString("        return 0\n")
	sb.WriteString("    fi\n\n")
	sb.WriteString("    if [ -e \"$DST\" ] || [ -L \"$DST\" ]; then\n")
	sb.WriteString("        SKIPPED_CONFLICT=$((SKIPPED_CONFLICT + 1))\n")
	sb.WriteString("        printf '[SKIP:CONFLICT] target exists: %s -> %s\\n' \"$REL_SRC\" \"$REL_DST\"\n")
	sb.WriteString("        return 0\n")
	sb.WriteString("    fi\n\n")
	sb.WriteString("    if [ \"$DRY_RUN\" -eq 1 ]; then\n")
	sb.WriteString("        printf '[DRY-RUN] mv -n -- %s %s\\n' \"$SRC\" \"$DST\"\n")
	sb.WriteString("        return 0\n")
	sb.WriteString("    fi\n\n")
	sb.WriteString("    if ! mv -n -- \"$SRC\" \"$DST\"; then\n")
	sb.WriteString("        SKIPPED_CONFLICT=$((SKIPPED_CONFLICT + 1))\n")
	sb.WriteString("        printf '[SKIP:CONFLICT] mv refused overwrite: %s -> %s\\n' \"$REL_SRC\" \"$REL_DST\"\n")
	sb.WriteString("        return 0\n")
	sb.WriteString("    fi\n")
	sb.WriteString("    if [ -e \"$SRC\" ] || [ ! -e \"$DST\" ]; then\n")
	sb.WriteString("        SKIPPED_CONFLICT=$((SKIPPED_CONFLICT + 1))\n")
	sb.WriteString("        printf '[SKIP:CONFLICT] target unchanged: %s -> %s\\n' \"$REL_SRC\" \"$REL_DST\"\n")
	sb.WriteString("        return 0\n")
	sb.WriteString("    fi\n")
	sb.WriteString("    APPLIED=$((APPLIED + 1))\n")
	sb.WriteString("    printf '[APPLIED] %s -> %s\\n' \"$REL_SRC\" \"$REL_DST\"\n")
	sb.WriteString("}\n\n")

	if len(ops) == 0 {
		sb.WriteString("# 本次体检没有可自动生成的本地重命名条目。\n\n")
	} else {
		sb.WriteString("# 以下操作已按路径深度倒序排列（先子项后父目录）\n")
		for _, op := range ops {
			sb.WriteString("do_rename ")
			sb.WriteString(POSIXSingleQuote(op.RelPath))
			sb.WriteString(" ")
			sb.WriteString(POSIXSingleQuote(op.ProposedRelPath))
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}

	sb.WriteString("printf 'Summary: mode=%s planned=%d applied=%d skipped_conflict=%d skipped_missing=%d\\n' \\\n")
	sb.WriteString("    \"$MODE_LABEL\" \"$PLANNED\" \"$APPLIED\" \"$SKIPPED_CONFLICT\" \"$SKIPPED_MISSING\"\n")

	return &FixScript{
		RunID:           run.ID,
		Filename:        filename,
		ContentType:     fixScriptContentType,
		OperationsCount: len(ops),
		Operations:      ops,
		Script:          sb.String(),
		Warning:         fixScriptWarningText,
	}, nil
}

func sanitizeScriptID(id string) string {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return "audit"
	}
	var b strings.Builder
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	res := b.String()
	if res == "" {
		return "audit"
	}
	if len(res) > 36 {
		res = res[:36]
	}
	return res
}

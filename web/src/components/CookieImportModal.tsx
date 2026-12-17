import { useEffect, useState, type FormEvent } from "react";
import { api, type AccountView, type CookieClientChannel } from "../api";
import { Modal } from "./Overlay";
import { AlertBanner, Button, Field, fieldDescribedBy, focusInvalidField } from "./ui";

export function CookieImportModal({
  account,
  defaultChannel,
  onClose,
  onImported,
}: {
  account: AccountView | null;
  defaultChannel: CookieClientChannel;
  onClose: () => void;
  onImported: (updated: AccountView) => void;
}) {
  const [channel, setChannel] = useState<CookieClientChannel>(defaultChannel);
  const [rawCookie, setRawCookie] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [cookieError, setCookieError] = useState<string | null>(null);
  const [submitError, setSubmitError] = useState<string | null>(null);

  useEffect(() => {
    if (account) {
      setChannel(defaultChannel);
      setRawCookie("");
      setCookieError(null);
      setSubmitError(null);
    }
  }, [account, defaultChannel]);

  const validateCookie = (val: string): string | null => {
    const trimmed = val.trim();
    if (!trimmed) return "请输入包含 UID、CID 与 SEID 的 Cookie 字符串。";
    const upper = trimmed.toUpperCase();
    if (!upper.includes("UID=") || !upper.includes("CID=") || !upper.includes("SEID=")) {
      return "格式不完整：必须同时包含 UID、CID 与 SEID 字段。";
    }
    return null;
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!account) return;
    const err = validateCookie(rawCookie);
    setCookieError(err);
    if (err) {
      focusInvalidField("cookie-import-raw");
      return;
    }

    setSubmitting(true);
    setSubmitError(null);
    try {
      const res = await api.importCookie(account.id, rawCookie.trim(), channel);
      setRawCookie("");
      onImported(res.account);
      onClose();
    } catch (apiErr) {
      setSubmitError(apiErr instanceof Error ? apiErr.message : "应急 Cookie 导入失败");
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <Modal
      open={Boolean(account)}
      title={`应急导入 Cookie · ${account?.name ?? ""}`}
      description="仅建议在扫码暂不可用时作为应急入口；导入后 Cookie 将立即通过 AES-256-GCM 加密存储，界面绝不回显明文。"
      onClose={() => {
        if (!submitting) {
          setRawCookie("");
          onClose();
        }
      }}
      footer={
        <>
          <Button
            variant="secondary"
            disabled={submitting}
            onClick={() => {
              setRawCookie("");
              onClose();
            }}
          >
            取消
          </Button>
          <Button
            type="submit"
            form="deck-cookie-import-form"
            variant="primary"
            loading={submitting}
            loadingText="校验并加密保存中…"
          >
            验证并加密导入
          </Button>
        </>
      }
    >
      <form id="deck-cookie-import-form" onSubmit={(e) => void handleSubmit(e)} noValidate className="flex flex-col gap-4">
        {submitError ? (
          <AlertBanner tone="danger" title="导入失败">
            {submitError}
          </AlertBanner>
        ) : null}

        <Field
          id="cookie-import-channel"
          label="独立端标识"
          help="用于标注该 Cookie 来源端类型，默认推荐支付宝小程序（alipaymini）。"
        >
          <select
            id="cookie-import-channel"
            className="deck-select"
            value={channel}
            onChange={(e) => setChannel(e.target.value as CookieClientChannel)}
            disabled={submitting}
          >
            <option value="alipaymini">支付宝小程序 (alipaymini，推荐)</option>
            <option value="wechatmini">微信小程序 (wechatmini)</option>
            <option value="tv">电视端 (tv)</option>
            <option value="qandroid">安卓平板端 (qandroid)</option>
          </select>
        </Field>

        <Field
          id="cookie-import-raw"
          label="原始 Cookie 字符串"
          required
          help="必须包含 UID、CID、SEID（可选 KID）；支持直接粘贴带 Cookie: 前缀的请求头片段。"
          error={cookieError}
        >
          <textarea
            id="cookie-import-raw"
            className="deck-textarea font-mono-code"
            placeholder="UID=...; CID=...; SEID=..."
            value={rawCookie}
            onChange={(e) => {
              setRawCookie(e.target.value);
              if (cookieError) setCookieError(validateCookie(e.target.value));
            }}
            onBlur={() => setCookieError(validateCookie(rawCookie))}
            aria-invalid={cookieError ? "true" : "false"}
            aria-describedby={fieldDescribedBy("cookie-import-raw", true, Boolean(cookieError))}
            disabled={submitting}
            required
          />
        </Field>
      </form>
    </Modal>
  );
}

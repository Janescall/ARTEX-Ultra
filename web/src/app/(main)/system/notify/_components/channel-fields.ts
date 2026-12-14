// 채널 필드 표와 설정 값을 해석하는 도구.
//
// 페이지와 분리한 이유는 이것이 뷰가 아니라 **데이터**이기 때문이다: 채널마다 어떤 필드가 있는지,
// 각각 어떤 컨트롤을 써야 하는지, 그리고 폼 텍스트와 설정 값(JSON) 사이의 양방향 변환을 설명한다.
// 파일을 따로 두면 채널을 추가할 때 여기만 고치면 되고 페이지 자체는 바꿀 필요가 없다.
//
// 이 파일은 순수 데이터 모듈(client component 아님)이라 useTranslations 를 호출할 수 없다.
// 그래서 문구를 여기에 박아 두지 않고 i18n 키(notifyPage 네임스페이스)를 저장하며, 이를 렌더링하는
// 컴포넌트(page.tsx / channel-form.tsx)가 t() 로 해석한다. 키는 ASCII 이고, 상류 중국어 원문은
// messages/zh.json 에 보존된다. 채널 유형 표시 이름은 notifyPage.kind.<kind> 를 쓴다.

// 채널별 설정 필드 정의.
//
// 여기서는 백엔드가 schema 를 내려 주게 하지 않고 프런트엔드 필드 표를 일부러 따로 둔다: 백엔드는
// Validate(필수/형식)만 맡고, UI 에 필요한 것은 배치와 컨트롤 유형이라 둘이 신경 쓰는 대상이 다르다.
// 유일한 결합 지점은 secret_keys 다. 어떤 필드를 비밀번호 입력란으로 렌더링할지는 백엔드가 알려 주는데,
// 어떤 값이 자격 증명인지는 채널 구현만 알기 때문이다(WeCom 은 Webhook 전체가 자격 증명이고,
// DingTalk 는 그중 secret 하나뿐이다). 채널을 추가할 때 여기에 항목이 빠지면 폼이 비어 보일 뿐
// 조용히 오류가 나지는 않는다(아래 hasFields 가 알려 준다).
//
// label / help / options[].label 에는 notifyPage 네임스페이스의 i18n 키를 저장하고,
// placeholder 는 리터럴 값을 그대로 둔다(URL, 예시이므로 번역하지 않음).
export type FieldKind = "text" | "password" | "number" | "select" | "textarea" | "switch" | "kv" | "list";
export interface FieldDef {
  key: string;
  /** notifyPage 네임스페이스의 i18n 키 */
  label: string;
  kind: FieldKind;
  placeholder?: string;
  /** notifyPage 네임스페이스의 i18n 키 */
  help?: string;
  /** options[].label 도 i18n 키 */
  options?: { value: string; label: string }[];
}
export const CHANNEL_FIELDS: Record<string, FieldDef[]> = {
  dingtalk: [
    {
      key: "webhook",
      label: "field.dingtalk.webhook.label",
      kind: "text",
      placeholder: "https://oapi.dingtalk.com/robot/send?access_token=...",
    },
    {
      key: "secret",
      label: "field.dingtalk.secret.label",
      kind: "password",
      help: "field.dingtalk.secret.help",
    },
  ],
  feishu: [
    {
      key: "webhook",
      label: "field.feishu.webhook.label",
      kind: "text",
      placeholder: "https://open.feishu.cn/open-apis/bot/v2/hook/...",
    },
    { key: "secret", label: "field.feishu.secret.label", kind: "password", help: "field.feishu.secret.help" },
  ],
  wecom: [
    {
      key: "webhook",
      label: "field.wecom.webhook.label",
      kind: "text",
      placeholder: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=...",
    },
  ],
  webhook: [
    {
      key: "url",
      label: "field.webhook.url.label",
      kind: "text",
      placeholder: "https://your-endpoint.example.com/hook",
    },
    {
      key: "method",
      label: "field.webhook.method.label",
      kind: "select",
      options: [
        { value: "POST", label: "field.webhook.method.opt.POST" },
        { value: "PUT", label: "field.webhook.method.opt.PUT" },
        { value: "PATCH", label: "field.webhook.method.opt.PATCH" },
        { value: "GET", label: "field.webhook.method.opt.GET" },
      ],
    },
    { key: "headers", label: "field.webhook.headers.label", kind: "kv", help: "field.webhook.headers.help" },
    {
      key: "body_template",
      label: "field.webhook.body_template.label",
      kind: "textarea",
      help: "field.webhook.body_template.help",
    },
  ],
  telegram: [
    { key: "bot_token", label: "field.telegram.bot_token.label", kind: "password", placeholder: "123456:ABC-DEF..." },
    { key: "chat_id", label: "field.telegram.chat_id.label", kind: "text", placeholder: "-1001234567890" },
    {
      key: "base_url",
      label: "field.telegram.base_url.label",
      kind: "text",
      placeholder: "https://api.telegram.org",
      help: "field.telegram.base_url.help",
    },
  ],
  email: [
    { key: "host", label: "field.email.host.label", kind: "text", placeholder: "smtp.example.com" },
    {
      key: "port",
      label: "field.email.port.label",
      kind: "number",
      placeholder: "587",
      help: "field.email.port.help",
    },
    { key: "username", label: "field.email.username.label", kind: "text" },
    { key: "password", label: "field.email.password.label", kind: "password" },
    { key: "from", label: "field.email.from.label", kind: "text", placeholder: "artex@example.com" },
    { key: "to", label: "field.email.to.label", kind: "list", help: "field.email.to.help" },
    { key: "tls", label: "field.email.tls.label", kind: "switch", help: "field.email.tls.help" },
  ],
};

// value 는 필터용 min_severity 값이고, label 은 notifyPage.severityOpt.* 의 i18n 키다.
export const SEVERITY_OPTIONS = [
  { value: "", label: "severityOpt.all" },
  { value: "low", label: "severityOpt.low" },
  { value: "medium", label: "severityOpt.medium" },
  { value: "high", label: "severityOpt.high" },
  { value: "critical", label: "severityOpt.critical" },
];

export type ChannelForm = {
  name: string;
  kind: string;
  mode: "realtime" | "digest";
  enabled: boolean;
  ratePerMin: string;
  config: Record<string, unknown>;
  minSeverity: string;
  includeText: string;
  excludeText: string;
  taskIDsText: string;
  assetIDsText: string;
  onStatusChange: boolean;
};

export const emptyForm = (kind: string): ChannelForm => ({
  name: "",
  kind,
  mode: "realtime",
  enabled: true,
  ratePerMin: "",
  config: {},
  minSeverity: "",
  includeText: "",
  excludeText: "",
  taskIDsText: "",
  assetIDsText: "",
  onStatusChange: false,
});

// parseKV 는 '한 줄에 KEY=VALUE' 형식의 텍스트 영역을 해석한다.
export function parseKV(text: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const line of text.split("\n")) {
    const t = line.trim();
    if (!t) continue;
    const i = t.indexOf("=");
    if (i > 0) out[t.slice(0, i).trim()] = t.slice(i + 1).trim();
  }
  return out;
}
// parseIDs 는 쉼표/공백으로 구분한 id 목록을 해석한다. 구분자로 전각 쉼표 '，'도 남겨 둔다:
// 사용자가 다른 곳에서 전각 쉼표가 든 목록을 붙여 넣을 수 있으며, 이는 화면 문구가 아니라 입력 해석 로직이다.
export function parseIDs(text: string): number[] {
  return text
    .split(/[\s,，]+/)
    .map((s) => s.trim())
    .filter(Boolean)
    .map((s) => Number(s))
    .filter((n) => Number.isFinite(n) && n > 0);
}
// parseKeywords 는 줄/쉼표로 구분한 키워드 목록을 해석한다(취약점 유형 이름에 공백이 있을 수 있어 줄이나 쉼표로 자른다).
// 마찬가지로 전각 쉼표 '，'를 구분자로 남겨 둔다(입력 해석이며 화면 표시가 아님).
export function parseKeywords(text: string): string[] {
  return text
    .split(/[\n,，]+/)
    .map((s) => s.trim())
    .filter(Boolean);
}

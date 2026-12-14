import { useMemo } from "react";

import { useTranslations } from "next-intl";

import toolSources from "./builtin-tool-sources.json";

// 기본 차단 규칙 이름·자산 규칙 메모·도구 설명은 DB 시드 데이터라 언어별로 둘 수 없다.
// 화면에서만 메시지 파일(web/messages/*.json 의 builtinRules, builtinAssetNotes, builtinTools)로
// 번역하고, DB 값이 시드 원문과 다르면(사용자가 고친 값, 코드에서 바뀐 설명) 그대로 보여 준다.
// 도구 설명 DB 값은 모델에게 전달되는 지침이므로 편집 폼에는 번역문을 넣지 않는다.
// 원문에 중괄호가 있어 ICU 파싱을 거치지 않도록 t.raw 로 읽는다.

const RULE_KEYS: Record<string, string> = {
  "[내장] 재귀적 강제 삭제 rm -rf": "rmRf",
  "[내장] 시스템 핵심 디렉터리 삭제": "rmSystemDirs",
  "[내장] 디스크 포맷 mkfs": "mkfs",
  "[내장] 디스크 장치 덮어쓰기 dd": "ddOverwrite",
  "[내장] Fork 폭탄": "forkBomb",
  "[내장] 종료 / 재부팅": "shutdownReboot",
  "[내장] 전체 프로세스 종료": "killAll",
  "[내장] 디스크 삭제 shred / wipe": "shredWipe",
  "[내장] 방화벽 규칙 초기화": "flushFirewall",
  "[내장] SQL DROP DATABASE / TABLE / SCHEMA": "sqlDrop",
  "[내장] SQL TRUNCATE": "sqlTruncate",
  "[내장] MongoDB drop / dropDatabase": "mongoDrop",
  "[내장] Redis FLUSHALL / FLUSHDB": "redisFlush",
  "[내장] curl / wget으로 DELETE 요청 전송": "curlWgetDelete",
  "[내장] Python HTTP 클라이언트 DELETE(requests/httpx/aiohttp)": "pythonHttpDelete",
  "[내장] 스크립트 내 HTTP DELETE 메서드 선언(JS/범용)": "scriptHttpDelete",
  "[내장] 일괄 초기화 / 삭제 엔드포인트 경로": "bulkClearPath",
  "[내장] 파괴적 시스템 명령": "destructiveCommand",
  "[내장] 데이터 유출 파이프": "exfilPipe",
  "[내장] 삭제 계열 엔드포인트 경로": "deletePath",
};

const ASSET_NOTE_KEYS: Record<string, string> = {
  "[내장] 정부 웹사이트 (.gov)": "govGlobal",
  "[내장] 정부 웹사이트 (.gov.cn)": "govCn",
  "[내장] 교육 웹사이트 (.edu)": "eduGlobal",
  "[내장] 교육 웹사이트 (.edu.cn)": "eduCn",
};

const TOOL_SOURCES: Record<string, string> = toolSources;

// 보고서 에이전트 프롬프트(agent/promptcatalog.go)가 지정한 한국어 소제목. 저장된 보고서는
// 고치지 않고 표시할 때만 바꾼다. 복사·내보내기는 원문 그대로다. PoC 는 번역하지 않는다.
const REPORT_HEADING_KEYS: Record<string, string> = {
  개요: "overview",
  "영향 및 위험": "impact",
  "영향 범위": "scope",
  "재현 단계": "reproduce",
  증거: "evidence",
  "근본 원인 분석": "rootCause",
  "수정 권고": "remediation",
};

export function useBuiltinLabels() {
  const tRule = useTranslations("builtinRules");
  const tNote = useTranslations("builtinAssetNotes");
  const tTool = useTranslations("builtinTools");
  const tHeading = useTranslations("builtinReportHeadings");

  return useMemo(() => {
    const ruleName = (name: string): string => {
      const key = RULE_KEYS[name];
      return key && tRule.has(key) ? (tRule.raw(key) as string) : name;
    };

    const assetNote = (note: string): string => {
      const key = ASSET_NOTE_KEYS[note];
      return key && tNote.has(key) ? (tNote.raw(key) as string) : note;
    };

    const toolDescription = (tool: { key: string; system: boolean; description: string }): string => {
      if (tool.system && TOOL_SOURCES[tool.key] === tool.description && tTool.has(tool.key)) {
        return tTool.raw(tool.key) as string;
      }
      return tool.description;
    };

    // 코드 블록 안의 줄은 증거 원문이므로 건드리지 않는다.
    const reportHeadings = (markdown: string): string => {
      let inFence = false;
      return markdown
        .split("\n")
        .map((line) => {
          if (/^\s*(```|~~~)/.test(line)) inFence = !inFence;
          if (inFence) return line;
          const match = /^(#{1,6}\s+)(.+?)\s*$/.exec(line);
          const key = match && REPORT_HEADING_KEYS[match[2]];
          return match && key ? match[1] + (tHeading.raw(key) as string) : line;
        })
        .join("\n");
    };

    return { ruleName, assetNote, toolDescription, reportHeadings };
  }, [tRule, tNote, tTool, tHeading]);
}

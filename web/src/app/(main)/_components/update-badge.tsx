"use client";

import * as React from "react";

import Link from "next/link";

import { ArrowUpCircleIcon } from "lucide-react";
import { useTranslations } from "next-intl";

import { api } from "@/lib/api";

/**
 * 상단 바의 '새 버전 있음' 안내: 페이지 전체를 불러올 때 한 번 조회하고, 업데이트가 있으면 버전 번호 옆에 표시하며,
 * 누르면 시스템 설정 페이지의 '버전과 업데이트' 카드로 바로 간다.
 *
 * 백엔드는 GitHub 조회 결과를 30 분간 캐시하므로, 여기서 마운트할 때마다 조회해도 안전하다.
 * 인증하지 않은 GitHub API 는 60 회/시간/IP 뿐이라, 그 캐시가 없으면 탭을 몇 개만 열어도
 * 할당량이 바닥나 정작 업데이트하려 할 때 조회가 안 된다.
 *
 * 조회 실패는 모두 조용히 넘긴다: 상단 바는 오류를 알릴 곳이 아니며, 사용자가 설정 페이지에서 '업데이트 확인'을 누르면 원인을 볼 수 있다.
 */
export function UpdateBadge() {
  const t = useTranslations("header");
  const [latest, setLatest] = React.useState("");

  React.useEffect(() => {
    let alive = true;
    api
      .checkUpdate()
      .then((r) => {
        // has_update 에는 이미 '버전 번호 비교 가능' 판단이 들어 있어, 개발 빌드에서는 이 안내가 켜지지 않는다.
        if (alive && r.has_update && r.latest) setLatest(r.latest.replace(/^v(?=\d)/, ""));
      })
      .catch(() => {
        // 조용히 넘김: 네트워크 없음 / GitHub 속도 제한은 상단 바에 오류를 띄울 일이 아니다.
      });
    return () => {
      alive = false;
    };
  }, []);

  if (!latest) return null;

  return (
    <Link
      href="/system/settings"
      title={t("updateTitle", { latest })}
      className="inline-flex items-center gap-1.5 rounded-full bg-primary px-2.5 py-1 font-medium text-primary-foreground text-xs transition-opacity hover:opacity-90"
    >
      {/* 숨 쉬는 점: 상단 바에는 요소가 많아 글자만으로는 놓치기 쉬우므로, 움직임으로 한눈에 보이게 한다. */}
      <span className="relative flex size-1.5">
        <span className="absolute inline-flex size-full animate-ping rounded-full bg-primary-foreground opacity-75" />
        <span className="relative inline-flex size-1.5 rounded-full bg-primary-foreground" />
      </span>
      <ArrowUpCircleIcon className="size-3.5" />
      <span className="hidden sm:inline">{t("updateBadge", { latest })}</span>
      <span className="sm:hidden">{t("updateBadgeShort")}</span>
    </Link>
  );
}

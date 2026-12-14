package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"
)

// smokeEnv 는 스모크 테스트로 띄운 자식 프로세스가 Bootstrap 을 바로 건너뛰게 한다.
//
// 엄밀히 말해 이것이 없어도 사고는 나지 않는다: 자식 프로세스의 os.Executable() 은 artex.new 라, 도출되는
// 모든 경로에 .new 접두사가 붙어 실제 업그레이드 파일에 닿지 않는다. 하지만 이런 우연에 기대는 것은 너무 취약하고,
// 명시적으로 단락시키면 한눈에 알 수 있으며 자식 프로세스의 쓸데없는 디스크 탐색도 한 번 줄인다.
const smokeEnv = "ARTEX_SELFUPDATE_SMOKE"

// Action 은 Bootstrap 이 main 에 주는 지시다.
type Action int

const (
	// Continue: 평소대로 server 를 시작한다.
	Continue Action = iota
	// Restart: 즉시 ExitRestart 로 종료해 감시 스크립트가 다시 띄우게 한다.
	Restart
)

// State 는 이번 시작 시점의 업그레이드 상태를 설명하며, /api/update/check 가 프런트엔드에
// "지난 업그레이드가 성공했는지 롤백됐는지"를 사실대로 알려 주는 데 쓴다.
type State struct {
	Pending     bool   // 교체 후 아직 안정성이 확인되지 않음
	RolledBack  bool   // 이번 시작에서 방금 자동 롤백을 수행함
	FailedStage bool   // 스테이징 파일이 검증/스모크를 통과하지 못해 폐기됨
	Detail      string // 사용자에게 보여 줄 한 줄 설명
}

// Bootstrap 은 main 의 맨 처음에 실행되며, 어떤 포트를 수신하거나 데이터베이스를 열기 전에 반드시 호출해야 한다.
//
// 세 가지 상황:
//
//	① 스테이징 파일 artex.new 가 있음 → 검증 + 스모크, 통과하면 교체하고 재시작 요구. 통과 못 하면 폐기하고 구버전 계속 실행
//	② 표시 파일만 남음                → 방금 교체를 마쳤다는 뜻이므로 시도를 1회 누적. 연속 실패가 충분히 많으면 롤백
//	③ 아무것도 없음                    → 정상 시작
func Bootstrap() (Action, State) {
	if os.Getenv(smokeEnv) != "" {
		return Continue, State{}
	}
	p, err := ResolvePaths()
	if err != nil {
		log.Printf("[update] skipping bootstrap: %v", err)
		return Continue, State{}
	}

	if _, err := os.Stat(p.New); err == nil {
		return applyStaged(p)
	}

	m, ok := readMarker(p.Marker)
	if !ok {
		return Continue, State{}
	}
	return confirmOrRollback(p, m)
}

// applyStaged 는 "스테이징 파일이 있는" 상황을 처리한다: 검증을 통과하면 교체하고, 실패하면 폐기한다.
//
// 이곳은 업그레이드 경로 전체에서 실행 파일을 덮어쓰는 유일한 곳이자 마지막 관문이다 — 스모크 테스트가
// 다운로드 손상, 아키텍처 오선택, 동적 링크 누락 같은 문제를 막아 낸다. 실행되지 않는 바이너리를 한 번이라도 통과시키면
// 감시 스크립트가 지칠 줄 모르고 계속 다시 띄우는데, Go 코드는 실행될 기회조차 없으니 자동 롤백도 불가능하다.
func applyStaged(p Paths) (Action, State) {
	m, _ := readMarker(p.Marker)

	if err := verifyStaged(p); err != nil {
		log.Printf("[update] staged version failed verification, discarded; continuing on current version: %v", err)
		cleanStaged(p)
		_ = os.Remove(p.Marker)
		return Continue, State{FailedStage: true, Detail: "새 버전 검증에 실패해 폐기했습니다: " + err.Error()}
	}

	if err := swap(p); err != nil {
		log.Printf("[update] version swap failed, continuing on current version: %v", err)
		cleanStaged(p)
		_ = os.Remove(p.Marker)
		return Continue, State{FailedStage: true, Detail: "버전 교체에 실패했습니다: " + err.Error()}
	}

	// 교체 성공. 표시는 남겨 두고, 다음 시작(새 버전으로 실행됨)에서 안정적인지 확인하게 한다.
	m.Attempts = 0
	if m.StagedAt == 0 {
		m.StagedAt = time.Now().Unix()
	}
	if err := writeMarker(p.Marker, m); err != nil {
		log.Printf("[update] failed to write upgrade marker (automatic rollback unavailable): %v", err)
	}
	log.Printf("[update] swapped to %s, exiting to restart (exit %d)", orUnknown(m.To), ExitRestart)
	return Restart, State{Pending: true}
}

// confirmOrRollback 은 "교체 후의 시작"을 처리한다: 시도 횟수를 누적하고, 한도를 넘으면 구버전을 되돌려 놓는다.
//
// 카운트는 Go 코드가 실행된 뒤에만 늘어나므로, "실행은 되지만 초기화 중에 크래시"
// (설정 비호환, 포트 점유, DB 마이그레이션 실패)하는 유형의 장애를 다룬다. "아예 exec 할 수 없음"은 교체 전의
// 스모크 테스트가 막아 내며, 둘을 합쳐야 완전해진다.
func confirmOrRollback(p Paths, m marker) (Action, State) {
	m.Attempts++
	if m.Attempts > maxAttempts {
		if err := rollback(p); err != nil {
			// 롤백까지 실패했으면 더는 재시작하지 않는다. 그렇지 않으면 무한 재시작에 빠진다. 표시를 지우고
			// 현재 상태대로 프로세스를 띄운다 — 뜨지 못하더라도 사용자는 적어도 로그에서 원인을 볼 수 있다.
			log.Printf("[update] new version failed to start %d times in a row and rollback failed: %v", maxAttempts, err)
			_ = os.Remove(p.Marker)
			return Continue, State{Detail: "새 버전 시작에 실패하고 롤백도 실패했습니다: " + err.Error()}
		}
		log.Printf("[update] new version failed to start %d times in a row, rolled back to %s, exiting to restart (exit %d)",
			maxAttempts, orUnknown(m.From), ExitRestart)
		_ = os.Remove(p.Marker)
		return Restart, State{RolledBack: true, Detail: fmt.Sprintf("새 버전 시작에 실패해 이전 버전으로 롤백했습니다(%s)", orUnknown(m.From))}
	}
	if err := writeMarker(p.Marker, m); err != nil {
		log.Printf("[update] failed to update upgrade marker: %v", err)
	}
	log.Printf("[update] starting new version (attempt %d/%d), upgrade is confirmed once it runs stably",
		m.Attempts, maxAttempts)
	return Continue, State{Pending: true}
}

// Settle 은 새 버전이 안정적으로 실행 중임을 확인하고 업그레이드 표시를 지운다.
//
// main 이 HTTP 수신을 시작한 뒤 지연 호출한다: 이 시간 동안 살아남아야 인정되며, 그렇지 않으면 표시가 그대로 남아
// 다음 시작에서 계속 시도 횟수를 누적하다 결국 롤백이 일어난다.
func Settle() {
	p, err := ResolvePaths()
	if err != nil {
		return
	}
	settle(p)
}

func settle(p Paths) {
	if _, ok := readMarker(p.Marker); !ok {
		return // 업그레이드 후의 시작이 아니므로 할 일이 없다
	}
	if err := os.Remove(p.Marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("[update] failed to clear upgrade marker: %v", err)
		return
	}
	log.Printf("[update] new version is stable, upgrade complete (previous version kept as %s)", p.Old)
}

// SettleDelay 는 "새 버전이 살아남았다"고 판정하는 데 필요한 실행 시간이다.
const SettleDelay = 30 * time.Second

// verifyStaged 는 스테이징 파일을 검증한다: 먼저 SHA256 을 대조한 다음, 실제로 띄워서 한 번 실행해 본다.
func verifyStaged(p Paths) error {
	want, err := os.ReadFile(p.Sum)
	if err != nil {
		return fmt.Errorf("체크섬 읽기 실패: %w", err)
	}
	got, err := fileSHA256(p.New)
	if err != nil {
		return fmt.Errorf("체크섬 계산 실패: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(string(want)), got) {
		return errors.New("SHA256 이 일치하지 않습니다(다운로드가 손상됐거나 변조됨)")
	}
	return smokeTest(p.New)
}

// smokeTest 는 -h 로 새 바이너리를 띄워 현재 시스템에서 정말 실행되는지 확인한다.
// 이로써 다운로드 잘림, 아키텍처 오선택(exec format error), 의존성 누락 같은 많은 문제를 막는다.
func smokeTest(bin string) error {
	if err := os.Chmod(bin, 0o755); err != nil {
		return fmt.Errorf("실행 권한 부여 실패: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, "-h")
	cmd.Env = append(os.Environ(), smokeEnv+"=1")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return errors.New("스모크 테스트 시간 초과(새 바이너리가 응답하지 않음)")
	}
	if err != nil {
		snippet := strings.TrimSpace(string(out))
		if len(snippet) > 300 {
			snippet = snippet[:300] + "…"
		}
		return fmt.Errorf("스모크 테스트 실패: %v: %s", err, snippet)
	}
	return nil
}

// swap 은 현재 바이너리를 스테이징된 새 버전으로 바꾼다.
//
// Unix 와 Windows 모두 실행 중인 실행 파일의 rename 을 허용한다(Windows 가 금지하는 것은 삭제와
// 덮어쓰기이며 rename 은 포함되지 않는다). 그래서 여기서는 플랫폼을 나눌 필요도, 먼저 자신을 멈출 필요도 없다.
func swap(p Paths) error {
	// Windows 의 rename 은 이미 있는 대상을 덮어쓰지 않으므로, 지난 업그레이드가 남긴 .old 를 먼저 지워야 한다.
	if err := os.Remove(p.Old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("이전 백업 %s 정리 실패: %w", p.Old, err)
	}
	if err := os.Rename(p.Current, p.Old); err != nil {
		return fmt.Errorf("현재 버전 백업 실패: %w", err)
	}
	if err := os.Rename(p.New, p.Current); err != nil {
		// 교체에 실패했는데 현재 버전은 이미 옮겨졌으므로 반드시 그대로 되돌려 놓아야 한다. 그렇지 않으면 다음 시작 때 실행 파일이 없다.
		if rerr := os.Rename(p.Old, p.Current); rerr != nil {
			return fmt.Errorf("새 버전 설치 실패(%v), 현재 버전 복구도 실패: %w", err, rerr)
		}
		return fmt.Errorf("새 버전 설치 실패: %w", err)
	}
	_ = os.Remove(p.Sum)
	return nil
}

// rollback 은 swap 이 백업한 구버전을 되돌려 놓는다.
func rollback(p Paths) error {
	if _, err := os.Stat(p.Old); err != nil {
		return fmt.Errorf("롤백할 백업이 없습니다(%s): %w", p.Old, err)
	}
	// 뜨지 못한 새 버전은 바로 지우지 않고 .failed 로 옮겨 문제 파악용으로 남긴다.
	failed := p.Current + ".failed"
	_ = os.Remove(failed)
	if err := os.Rename(p.Current, failed); err != nil {
		return fmt.Errorf("실패한 버전 이동 실패: %w", err)
	}
	if err := os.Rename(p.Old, p.Current); err != nil {
		return fmt.Errorf("이전 버전 복구 실패: %w", err)
	}
	return nil
}

// Rollback 은 /api/update/rollback 의 구현이다: 직전 버전으로 능동적으로 되돌린다.
// 교체만 하며, 재시작은 역시 감시 스크립트에 맡긴다(호출자가 이어서 ExitRestart 로 종료).
func Rollback() error {
	p, err := ResolvePaths()
	if err != nil {
		return err
	}
	if _, err := os.Stat(p.Old); err != nil {
		return errors.New("롤백할 이전 버전이 없습니다(" + p.Old + " 없음)")
	}
	cleanStaged(p)
	if err := smokeTest(p.Old); err != nil {
		return fmt.Errorf("이전 버전을 실행할 수 없어 롤백을 거부합니다: %w", err)
	}
	// 현재와 백업을 맞바꾼다: 롤백한 뒤에도 다시 되돌릴 수 있다.
	tmp := p.Current + ".swap"
	_ = os.Remove(tmp)
	if err := os.Rename(p.Current, tmp); err != nil {
		return fmt.Errorf("현재 버전 이동 실패: %w", err)
	}
	if err := os.Rename(p.Old, p.Current); err != nil {
		_ = os.Rename(tmp, p.Current)
		return fmt.Errorf("이전 버전 설치 실패: %w", err)
	}
	if err := os.Rename(tmp, p.Old); err != nil {
		log.Printf("[update] failed to tidy backups after rollback (no runtime impact): %v", err)
	}
	_ = os.Remove(p.Marker)
	return nil
}

// HasBackup 은 롤백할 수 있는 직전 버전이 있는지 알려 주며, 프런트엔드가 롤백 버튼을 보여 줄지 결정하는 데 쓴다.
func HasBackup() bool {
	p, err := ResolvePaths()
	if err != nil {
		return false
	}
	_, err = os.Stat(p.Old)
	return err == nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "알 수 없는 버전"
	}
	return s
}

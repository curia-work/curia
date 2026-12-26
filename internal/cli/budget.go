package cli

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/hooks"
	"github.com/curia-work/curia/internal/registry"
)

// runBudget executes `curia budget` natively in pure Go, reusing internal/usage via internal/hooks.
func runBudget(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"off": true},
		map[string]bool{"until": true, "from": true, "usd": true, "add": true, "worker": true},
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "budget: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia budget [--until WHEN] [--from WHEN] [--usd N] [--add N] [--off] [--worker NAME]")
		return 0
	}

	parseFloatOpt := func(key string) (*float64, bool, int) {
		if !pa.hasVal[key] {
			return nil, false, 0
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(pa.values[key]), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			fmt.Fprintf(os.Stderr, "budget: invalid --%s %q\n", key, pa.values[key])
			return nil, false, 2
		}
		return &v, true, 0
	}

	usdVal, hasUSD, code := parseFloatOpt("usd")
	if code != 0 {
		return code
	}
	addVal, hasAdd, code := parseFloatOpt("add")
	if code != 0 {
		return code
	}

	home := config.DefaultHome()
	eng := hooks.NewEngine(home)
	cfg := config.Load(home)

	if pa.hasVal["worker"] && strings.TrimSpace(pa.values["worker"]) != "" {
		return runWorkerBudgetChange(eng, cfg, strings.TrimSpace(pa.values["worker"]), usdVal, hasUSD, addVal, hasAdd, pa.bools["off"])
	}

	nowT := time.Now()

	if pa.bools["off"] {
		wasFrozen := false
		err := eng.UpdateBudget(func(cur *hooks.BudgetWindow) (*hooks.BudgetWindow, bool, error) {
			wasFrozen = cur != nil && cur.Frozen
			return nil, true, nil
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "budget: %v\n", err)
			return 1
		}
		fmt.Println(cfg.Tr("预算窗口已关。", "Budget window off."))
		if wasFrozen {
			eng.ResumeFrozen(cfg.Tr("预算窗口已关", "budget window turned off"))
		}
		return 0
	}

	if !pa.hasVal["until"] && !hasUSD && !hasAdd && !pa.hasVal["from"] {
		b := eng.ReadBudget()
		if b == nil {
			fmt.Println(cfg.Tr("没有预算窗口。", "No budget window."))
			return 0
		}
		st, why, spent := eng.BudgetState(b, nowT)
		capZh, capEn := "", ""
		if b.USD != nil && *b.USD > 0 {
			capZh = fmt.Sprintf("，上限 %s", hooks.Money(*b.USD))
			capEn = fmt.Sprintf(", cap %s", hooks.Money(*b.USD))
		}
		whyZh, whyEn := "", ""
		if why != "" {
			whyZh = fmt.Sprintf("（%s）", why)
			whyEn = fmt.Sprintf(" (%s)", why)
		}
		fmt.Println(cfg.Tr(
			fmt.Sprintf("预算窗口：%s – %s%s；已花 %s；状态 %s%s",
				hooks.ShowTime(b.Start, true), hooks.ShowTime(b.Until, true), capZh, hooks.Money(spent), st, whyZh),
			fmt.Sprintf("Budget window: %s – %s%s; spent %s; state %s%s",
				hooks.ShowTime(b.Start, false), hooks.ShowTime(b.Until, false), capEn, hooks.Money(spent), st, whyEn),
		))
		return 0
	}

	var untilT *time.Time
	if pa.hasVal["until"] {
		t, err := hooks.ParseWhen(pa.values["until"], nowT)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		untilT = &t
	}
	var startT *time.Time
	if pa.hasVal["from"] {
		t, err := hooks.ParseWhen(pa.values["from"], nowT)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		startT = &t
	}

	// Pre-compute spend outside budget.lock when --add is invoked on a window without a USD cap.
	var preSpent float64
	if hasAdd {
		if snap := eng.ReadBudget(); snap != nil && (snap.USD == nil || *snap.USD <= 0) {
			preSpent = eng.WindowSpentUSD(snap)
		}
	}

	var (
		saved     *hooks.BudgetWindow
		wasFrozen bool
		booked    bool
		errMsg    string
	)
	err = eng.UpdateBudget(func(cur *hooks.BudgetWindow) (*hooks.BudgetWindow, bool, error) {
		wasFrozen = cur != nil && cur.Frozen
		if hasAdd {
			if cur == nil {
				errMsg = cfg.Tr(
					"没有预算窗口可以追加；先 curia budget --until <时间> [--usd N]。",
					"No budget window to add to; set one with curia budget --until <time> [--usd N].",
				)
				return nil, false, nil
			}
			curUntil, pErr := hooks.ParseWhen(cur.Until, nowT)
			if untilT == nil && pErr == nil && !curUntil.After(nowT) {
				errMsg = cfg.Tr(
					fmt.Sprintf("窗口已在 %s 到点，追加金额时要同时给新的 --until。", hooks.ShowTime(cur.Until, true)),
					fmt.Sprintf("The window ended at %s; give a new --until along with --add.", hooks.ShowTime(cur.Until, false)),
				)
				return nil, false, nil
			}
			baseUSD := preSpent
			if cur.USD != nil && *cur.USD > 0 {
				baseUSD = *cur.USD
			}
			newUSD := baseUSD + *addVal
			cur.USD = &newUSD
			if untilT != nil {
				cur.Until = untilT.Format(time.RFC3339)
			}
			cur.Frozen = false
			cur.FrozenWhy = ""
			saved = cur
			return cur, true, nil
		}

		if startT != nil && startT.After(nowT) {
			if untilT == nil || !untilT.After(*startT) {
				errMsg = cfg.Tr("--from 要配一个在它之后的 --until。", "--from needs an --until after it.")
				return nil, false, nil
			}
			prevFrozenWhy := ""
			if cur != nil {
				prevFrozenWhy = cur.FrozenWhy
			}
			next := &hooks.BudgetWindow{
				Start:     startT.Format(time.RFC3339),
				Until:     untilT.Format(time.RFC3339),
				USD:       usdVal,
				Frozen:    wasFrozen,
				FrozenWhy: prevFrozenWhy,
				SetAt:     nowT.Format(time.RFC3339),
			}
			booked = true
			saved = next
			return next, true, nil
		}

		if untilT == nil {
			errMsg = cfg.Tr("要给 --until（截止时间）。", "Give --until (when the window ends).")
			return nil, false, nil
		}
		activeExisting := false
		if cur != nil && !wasFrozen {
			if st, pErr := time.Parse(time.RFC3339, cur.Start); pErr == nil && !st.After(nowT) {
				activeExisting = true
			}
		}
		var next *hooks.BudgetWindow
		if activeExisting {
			cur.Until = untilT.Format(time.RFC3339)
			if hasUSD {
				cur.USD = usdVal
			}
			next = cur
		} else {
			next = &hooks.BudgetWindow{
				Start:  nowT.Format(time.RFC3339),
				Until:  untilT.Format(time.RFC3339),
				USD:    usdVal,
				Frozen: false,
				SetAt:  nowT.Format(time.RFC3339),
			}
		}
		next.Frozen = false
		next.FrozenWhy = ""
		saved = next
		return next, true, nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "budget: %v\n", err)
		return 1
	}
	if errMsg != "" {
		fmt.Fprintln(os.Stderr, errMsg)
		return 1
	}

	if booked {
		rid, err := eng.BookBudgetReminder(saved.Start)
		if err != nil {
			fmt.Fprintf(os.Stderr, "budget: reminder: %v\n", err)
			return 1
		}
		capZh, capEn := "", ""
		if usdVal != nil && *usdVal > 0 {
			capZh = fmt.Sprintf("，上限 %s", hooks.Money(*usdVal))
			capEn = fmt.Sprintf(", cap %s", hooks.Money(*usdVal))
		}
		frzZh, frzEn := "", ""
		if wasFrozen {
			frzZh = fmt.Sprintf("；在那之前保持冻结（%s 到点解除）", rid)
			frzEn = fmt.Sprintf("; frozen until then (%s opens it)", rid)
		}
		fmt.Println(cfg.Tr(
			fmt.Sprintf("预约了预算窗口 %s – %s%s%s", hooks.ShowTime(saved.Start, true), hooks.ShowTime(saved.Until, true), capZh, frzZh),
			fmt.Sprintf("Booked a budget window %s – %s%s%s", hooks.ShowTime(saved.Start, false), hooks.ShowTime(saved.Until, false), capEn, frzEn),
		))
		return 0
	}

	_, _, spent := eng.BudgetState(saved, nowT)
	capZh, capEn := "", ""
	if saved.USD != nil && *saved.USD > 0 {
		capZh = fmt.Sprintf("，上限 %s", hooks.Money(*saved.USD))
		capEn = fmt.Sprintf(", cap %s", hooks.Money(*saved.USD))
	}
	fmt.Println(cfg.Tr(
		fmt.Sprintf("预算窗口：到 %s%s；已花 %s", hooks.ShowTime(saved.Until, true), capZh, hooks.Money(spent)),
		fmt.Sprintf("Budget window: until %s%s; spent %s", hooks.ShowTime(saved.Until, false), capEn, hooks.Money(spent)),
	))
	if wasFrozen {
		eng.ResumeFrozen(cfg.Tr("用户追加了预算", "the user extended the budget"))
	}
	return 0
}

func runWorkerBudgetChange(eng *hooks.Engine, cfg *config.Config, rawName string, usdVal *float64, hasUSD bool, addVal *float64, hasAdd bool, off bool) int {
	name := eng.Registry.Resolve(rawName)
	var capPtr *float64
	var workerSnap registry.Worker
	var errMsg string

	err := eng.Registry.Update(func(reg *registry.Registry) error {
		w := reg.Workers[name]
		if w == nil {
			errMsg = fmt.Sprintf("no worker %s", name)
			return nil
		}
		agent := strings.ToLower(strings.TrimSpace(w.String("agent")))
		if agent != "" && agent != "claude" {
			errMsg = fmt.Sprintf("%s is a %s worker; curia can't see what it spends, so it can't have a budget", name, agent)
			return nil
		}
		switch {
		case off:
			delete(w, "budget_usd")
		case hasAdd:
			cur := 0.0
			if f, ok := w["budget_usd"].(float64); ok {
				cur = f
			}
			v := cur + *addVal
			w["budget_usd"] = v
			capPtr = &v
		case hasUSD:
			v := *usdVal
			w["budget_usd"] = v
			capPtr = &v
		default:
			errMsg = "budget --worker NAME needs --usd N, --add N or --off"
			return nil
		}
		cp := make(registry.Worker, len(w))
		for k, v := range w {
			cp[k] = v
		}
		workerSnap = cp
		return nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "budget: %v\n", err)
		return 1
	}
	if errMsg != "" {
		fmt.Fprintln(os.Stderr, errMsg)
		return 1
	}

	eng.SetWorkerBudgetMarker(name, capPtr)
	spent := eng.WorkerSpentUSD(name, workerSnap)
	if capPtr != nil && *capPtr > 0 {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("%s：额度 %s，已花 %s", name, hooks.Money(*capPtr), hooks.Money(spent)),
			fmt.Sprintf("%s: budget %s, spent %s", name, hooks.Money(*capPtr), hooks.Money(spent)),
		))
	} else {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("%s：不再设额度", name),
			fmt.Sprintf("%s: no budget any more", name),
		))
	}
	if capPtr == nil || spent < *capPtr {
		if eng.NotifyWorkerBudgetResumed(name, workerSnap, capPtr) {
			fmt.Println(cfg.Tr(fmt.Sprintf("已通知 %s 继续。", name), fmt.Sprintf("Told %s to carry on.", name)))
		}
	}
	return 0
}

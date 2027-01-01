| arm | runs | created to ContainersReady, s | created to Ready, s | Ready after ContainersReady, max s | results |
|---|---|---|---|---|---|
| j4 | 3 | 105 (104-106) | 105 (104-106) | 0 | baseline-j-1 none/none, baseline-j-2 none/none, baseline-j-3 none/none |
| k0 | 3 | 105 (105-105) | 106 (105-106) | 1 | baseline-k0-1 captured/captured, baseline-k0-2 captured/captured, baseline-k0-3 captured/captured |
| k | 3 | 78 (78-78) | 78 (78-79) | 1 | baseline-k-1 hit/hit, baseline-k-2 hit/hit, baseline-k-3 hit/hit |

PASS  k0: ContainersReady 105 s, within 1 s of arm j4's Ready, 105 s (medians)
PASS  k0: Ready at most 2 s after ContainersReady in every run, worst 1 s
PASS  k0: every run captured
PASS  k: Ready 78 s, 91 s or less (median of 3 valid runs, 0 void)
PASS  k: 27 s better than arm j4, 13 s or more (medians)
PASS  k: Ready at most 1 s after ContainersReady in every run, worst 1 s
info  arm k0: the compile cache volume mounted in 0.054 s (median of 3), 0.054 s at most
info  arm k: the compile cache volume mounted in 0.239 s (median of 3), 0.239 s at most

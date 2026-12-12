# Floral assets

The owner-supplied `XeroxGo_Display_Inter.html` and `XeroxGo_Error_Screens_Inter.html` are visual references. The kiosk embeds the extracted image and font files.

| Asset | Source | Dimensions | Bytes | SHA-256 |
| --- | --- | ---: | ---: | --- |
| `floral_background.jpg` | JPEG data URI in both references | 1344 × 756 | 391322 | `345398a7a6b95f6c28d5a859d360b17ef95e231ee392a9b8274e508116e1a2a5` |
| `floral_logo.png` | `svg.brand-logo` in both references | 1543 × 194 | 31396 | `2b1577e9607dea2d7600e9887de692d55c959a85a609a770d6c86cc8088b242a` |
| `floral_success_checkmark.png` | `.success-badge svg` in the display reference | 448 × 328 | 8055 | `6b918a1d07f2c0d9e7e36144dc0a470492002cb31308048911ed8a16d5234473` |
| `floral_warning_triangle.png` | `.warning-badge svg` in the error reference | 608 × 520 | 22092 | `a46b8bd07644302b087f30bc5e085dd2323fedd7644c7e07bc4e1956d3294dce` |
| `Inter-Medium.ttf` | Inter 4.1, `extras/ttf/Inter-Medium.ttf` | — | 417300 | `97ad806f526e41546d46365bb3a393145f75b7b1568913db74549ad8b8dba872` |
| `Inter-SemiBold.ttf` | Inter 4.1, `extras/ttf/Inter-SemiBold.ttf` | — | 419744 | `78a843fade9d4612a5567302fb595b56976eb5fcebf4fea5a5912d638bafcde3` |

## Reproduce the extraction

1. In each original HTML file, match `data:image/jpeg;base64,([A-Za-z0-9+/=]+)`. Decode the captured group with Python's `base64.b64decode(payload, validate=True)`. Compare the decoded byte sequences and write either sequence directly as the JPEG. Check the size, dimensions, and hash in the table.
2. Extract each complete SVG element listed in the table. In the logo, replace `var(--text-espresso)` or `var(--espresso)` with `#593A2E`, and `var(--accent-red)` or `var(--rose)` with `#B84A48`. The two resolved logo SVGs match. In the success icon, replace `currentColor` with the effective rose `#B84A48`. In the warning icon, use `#842B30` from the later error CSS override. Preserve the viewBox, paths, fill rules, stroke widths, caps, and joins.
3. Render each SVG by itself in headless Chrome 158.0.8127.107 with Playwright. Set the viewport to the PNG dimensions in the table and device scale factor to 1. Prepend `<style>html,body{margin:0}svg{display:block;width:100vw;height:100vh}</style>` to the SVG and take a PNG screenshot with `omit_background=True`. The icon dimensions are four times their viewBox dimensions.
4. Extract the two static TTFs and `LICENSE.txt` from the official [Inter 4.1 release archive](https://github.com/rsms/inter/releases/download/v4.1/Inter-4.1.zip). Store the license as [Inter-OFL.txt](Inter-OFL.txt). Verify the PostScript names `Inter-Medium` and `Inter-SemiBold`, `OS/2.usWeightClass` values 500 and 600, and absence of an `fvar` table. Both faces identify as `Version 4.001;git-9221beed3`, matching the checked-in Regular and Bold version. The font license is SIL Open Font License 1.1.

For a browser header reference, open a temporary copy of either original HTML at 1280 × 720 and device scale factor 1. Preserve the original styles, remove scripts and external stylesheet links, load the local Inter files as `@font-face` at their recorded weights, and set the clock text to `10:30 AM` and `Thu, Jan 1`. The header comparison uses the same clock in the native preview.

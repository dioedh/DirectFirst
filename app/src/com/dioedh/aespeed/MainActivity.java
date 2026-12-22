package com.dioedh.aespeed;

import android.app.Activity;
import android.content.Intent;
import android.content.pm.PackageInfo;
import android.graphics.Typeface;
import android.net.Uri;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.provider.DocumentsContract;
import android.text.InputType;
import android.text.TextUtils;
import android.util.TypedValue;
import android.view.Gravity;
import android.view.View;
import android.widget.Button;
import android.widget.CheckBox;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.ProgressBar;
import android.widget.ScrollView;
import android.widget.TextView;
import android.widget.Toast;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.BufferedReader;
import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.io.OutputStream;
import java.text.SimpleDateFormat;
import java.util.ArrayList;
import java.util.Date;
import java.util.List;
import java.util.Locale;

// 三页结构：底部导航在「测速 / 订阅 / 设置」之间跳转。
//   测速页：排名表 + 测试一次 + 导出节点 + 导入节点
//   订阅页：加订阅 + 已存列表（可删）+ 手动拉取 + 导入/导出订阅
//   设置页：订阅统计 + 恢复内置 / 清空 + 版本说明
// 全程手动：无定时器、无后台任务、无开机自启；不操作就不联网。
// 引擎是本 APK 自带的 arm64 可执行文件，跑在应用自己权限下：不 root、不建 tun、不碰系统流量。
public class MainActivity extends Activity {

    private static final int BG = 0xFF0E1116, CARD = 0xFF161B22, LINE = 0xFF21262D,
            TXT = 0xFFE6EDF3, DIM = 0xFF8B949E, OK = 0xFF3FB950, WARN = 0xFFD29922, NAV = 0xFF1C2128;

    private static final int PAGE_HOME = 0, PAGE_SUB = 1, PAGE_SET = 2;
    private static final int REQ_SUB_IMPORT = 1, REQ_NODE_IMPORT = 2, REQ_DIR_PICK = 3;

    private final Handler ui = new Handler(Looper.getMainLooper());

    private View pageHome, pageSub, pageSet;
    private Button navHome, navSub, navSet;
    private TextView titleView;

    // 测速页
    private TextView homeStatus;
    private ProgressBar bar;
    private LinearLayout rows;
    private Button runBtn, exportBtn, importNodeBtn;

    // 订阅页
    private EditText input;
    private Button addBtn, pullBtn, exportSubBtn, importSubBtn;
    private TextView subStatus;
    private LinearLayout subList;

    // 设置页
    private TextView statText;

    private File outDir, workDir;
    private Process proc;
    private volatile boolean busy;
    private final List<File> exports = new ArrayList<>();
    private String lastRankText = "";
    private String pendingNodeFile = "";
    // 导出暂存：选完目录后再落盘，文件由用户选的文件夹决定。
    private String pendingExportBody = "";
    private int pendingExportCount = 0, pendingNoUri = 0;

    // 结果勾选：合格行可勾选，顶部全选；导出只出勾选的节点。
    private final java.util.Set<String> selectedNames = new java.util.HashSet<>();
    private final List<RowEntry> rowsData = new ArrayList<>();
    // 最近一轮合格/不合格两段，Activity 重建或回页时从落盘 json 恢复，避免空表。
    private final List<RowEntry> lastPass = new ArrayList<>();
    private final List<RowEntry> lastFail = new ArrayList<>();
    private CheckBox selectAllBox;
    private boolean suppressAllListener = false;

    private static class RowEntry {
        final String name, reach, kb, uri;
        final int reachN, cover;
        final int color;
        final boolean ok;
        final boolean[] sites;
        RowEntry(String n, String r, String k, String u, int rn, int cv, int c, boolean o, boolean[] s) {
            name = n; reach = r; kb = k; uri = u; reachN = rn; cover = cv; color = c; ok = o; sites = s;
        }
    }

    // 站点顺序与引擎 rank.go siteDefs 一致：gg / yt / tg（GitHub 站由本机模块接管，不计分）。
    private static final String[] SITE_KEYS = {"gg", "yt", "tg"};

    private static boolean[] parseSites(JSONArray a) {
        boolean[] s = new boolean[SITE_KEYS.length];
        if (a == null) return s;
        for (int i = 0; i < SITE_KEYS.length && i < a.length(); i++) s[i] = a.optBoolean(i);
        return s;
    }

    @Override
    protected void onCreate(Bundle b) {
        super.onCreate(b);
        outDir = new File(getExternalFilesDir(null), "out");
        workDir = new File(getFilesDir(), "run");
        outDir.mkdirs();
        workDir.mkdirs();
        setContentView(buildUi());
        switchPage(PAGE_HOME);
        restoreLastResult();
    }

    private View buildUi() {
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackgroundColor(BG);
        int pad = dp(14);

        titleView = new TextView(this);
        titleView.setTextColor(TXT);
        titleView.setTextSize(20);
        titleView.setTypeface(Typeface.DEFAULT_BOLD);
        LinearLayout.LayoutParams tp = new LinearLayout.LayoutParams(-1, -2);
        tp.leftMargin = pad; tp.rightMargin = pad; tp.topMargin = pad; tp.bottomMargin = dp(10);
        root.addView(titleView, tp);

        LinearLayout pageBox = new LinearLayout(this);
        pageBox.setOrientation(LinearLayout.VERTICAL);
        pageHome = buildHomePage();
        pageSub = buildSubPage();
        pageSet = buildSetPage();
        pageBox.addView(pageHome, new LinearLayout.LayoutParams(-1, -1));
        pageBox.addView(pageSub, new LinearLayout.LayoutParams(-1, -1));
        pageBox.addView(pageSet, new LinearLayout.LayoutParams(-1, -1));
        root.addView(pageBox, new LinearLayout.LayoutParams(-1, 0, 1f));

        LinearLayout nav = new LinearLayout(this);
        nav.setOrientation(LinearLayout.HORIZONTAL);
        nav.setBackgroundColor(NAV);
        nav.setPadding(dp(4), dp(8), dp(4), dp(8));
        navHome = makeNav("测速", new View.OnClickListener() {
            public void onClick(View v) { switchPage(PAGE_HOME); }
        });
        navSub = makeNav("订阅", new View.OnClickListener() {
            public void onClick(View v) { switchPage(PAGE_SUB); }
        });
        navSet = makeNav("设置", new View.OnClickListener() {
            public void onClick(View v) { switchPage(PAGE_SET); }
        });
        nav.addView(navHome, new LinearLayout.LayoutParams(0, -2, 1f));
        nav.addView(navSub, new LinearLayout.LayoutParams(0, -2, 1f));
        nav.addView(navSet, new LinearLayout.LayoutParams(0, -2, 1f));
        root.addView(nav, new LinearLayout.LayoutParams(-1, -2));
        return root;
    }

    private Button makeNav(String label, View.OnClickListener l) {
        Button b = new Button(this);
        b.setText(label);
        b.setTextSize(14);
        b.setOnClickListener(l);
        return b;
    }

    private void switchPage(int page) {
        pageHome.setVisibility(page == PAGE_HOME ? View.VISIBLE : View.GONE);
        pageSub.setVisibility(page == PAGE_SUB ? View.VISIBLE : View.GONE);
        pageSet.setVisibility(page == PAGE_SET ? View.VISIBLE : View.GONE);
        navHome.setTextColor(page == PAGE_HOME ? TXT : DIM);
        navSub.setTextColor(page == PAGE_SUB ? TXT : DIM);
        navSet.setTextColor(page == PAGE_SET ? TXT : DIM);
        String[] titles = {"节点测速", "订阅管理", "设置"};
        titleView.setText(titles[page]);
        if (page == PAGE_HOME) {
            if (!rowsData.isEmpty()) renderRows();
        }
        if (page == PAGE_SUB) loadSubList();
        if (page == PAGE_SET) refreshStats();
    }

    // ───────── 测速页 ─────────

    private View buildHomePage() {
        LinearLayout p = new LinearLayout(this);
        p.setOrientation(LinearLayout.VERTICAL);
        int pad = dp(14);
        p.setPadding(pad, 0, pad, 0);

        LinearLayout head = new LinearLayout(this);
        head.setOrientation(LinearLayout.HORIZONTAL);
        head.setPadding(dp(4), dp(4), dp(4), dp(6));
        selectAllBox = new CheckBox(this);
        selectAllBox.setChecked(false);
        selectAllBox.setOnCheckedChangeListener(new android.widget.CompoundButton.OnCheckedChangeListener() {
            public void onCheckedChanged(android.widget.CompoundButton b, boolean checked) {
                if (suppressAllListener) return;
                for (RowEntry e : rowsData) {
                    if (!e.ok) continue;
                    if (checked) selectedNames.add(e.name);
                    else selectedNames.remove(e.name);
                }
                renderRows();
                refreshSelectAll();
            }
        });
        head.addView(selectAllBox, new LinearLayout.LayoutParams(dp(34), -2));
        head.addView(cell("#", 30, DIM, 12, false));
        head.addView(cell("节点", 0, DIM, 12, false), new LinearLayout.LayoutParams(0, -2, 1f));
        LinearLayout headSites = new LinearLayout(this);
        headSites.setOrientation(LinearLayout.HORIZONTAL);
        for (String k : SITE_KEYS) headSites.addView(cell(k, 30, DIM, 11, false));
        head.addView(headSites);
        head.addView(cell("吞吐", 88, DIM, 12, false));
        p.addView(head);

        ScrollView sv = new ScrollView(this);
        rows = new LinearLayout(this);
        rows.setOrientation(LinearLayout.VERTICAL);
        sv.addView(rows, new LinearLayout.LayoutParams(-1, -2));
        p.addView(sv, new LinearLayout.LayoutParams(-1, 0, 1f));

        bar = new ProgressBar(this, null, android.R.attr.progressBarStyleHorizontal);
        bar.setMax(100); bar.setProgress(0);
        p.addView(bar, new LinearLayout.LayoutParams(-1, dp(4)));

        homeStatus = new TextView(this);
        homeStatus.setText("待机");
        homeStatus.setTextColor(DIM);
        homeStatus.setTextSize(12);
        homeStatus.setPadding(0, dp(8), 0, dp(8));
        p.addView(homeStatus);

        LinearLayout btns = new LinearLayout(this);
        btns.setOrientation(LinearLayout.HORIZONTAL);
        runBtn = new Button(this);
        runBtn.setText("测试一次");
        runBtn.setTextSize(14);
        runBtn.setOnClickListener(new View.OnClickListener() {
            public void onClick(View v) { start(); }
        });
        exportBtn = new Button(this);
        exportBtn.setText("导出节点");
        exportBtn.setTextSize(13);
        exportBtn.setEnabled(false);
        exportBtn.setOnClickListener(new View.OnClickListener() {
            public void onClick(View v) { export(); }
        });
        importNodeBtn = new Button(this);
        importNodeBtn.setText("导入节点");
        importNodeBtn.setTextSize(13);
        importNodeBtn.setOnClickListener(new View.OnClickListener() {
            public void onClick(View v) { pickFile(REQ_NODE_IMPORT); }
        });
        btns.addView(runBtn, new LinearLayout.LayoutParams(0, -2, 1f));
        LinearLayout.LayoutParams ep = new LinearLayout.LayoutParams(0, -2, 0.8f);
        ep.leftMargin = dp(8);
        btns.addView(exportBtn, ep);
        LinearLayout.LayoutParams ip = new LinearLayout.LayoutParams(0, -2, 0.8f);
        ip.leftMargin = dp(8);
        btns.addView(importNodeBtn, ip);
        p.addView(btns, new LinearLayout.LayoutParams(-1, -2));
        return p;
    }

    // ───────── 订阅页 ─────────

    private View buildSubPage() {
        LinearLayout p = new LinearLayout(this);
        p.setOrientation(LinearLayout.VERTICAL);
        int pad = dp(14);
        p.setPadding(pad, 0, pad, 0);

        LinearLayout card = new LinearLayout(this);
        card.setOrientation(LinearLayout.VERTICAL);
        card.setBackgroundColor(CARD);
        card.setPadding(dp(12), dp(12), dp(12), dp(12));

        input = new EditText(this);
        input.setHint("订阅链接（可含 {DATE}），或节点文件路径");
        input.setHintTextColor(0xFF6E7681);
        input.setTextColor(TXT);
        input.setTextSize(13);
        input.setSingleLine(true);
        input.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_URI);
        card.addView(input, new LinearLayout.LayoutParams(-1, -2));

        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        addBtn = new Button(this);
        addBtn.setText("加入订阅");
        addBtn.setTextSize(13);
        addBtn.setOnClickListener(new View.OnClickListener() {
            public void onClick(View v) { addSub(); }
        });
        pullBtn = new Button(this);
        pullBtn.setText("拉取订阅");
        pullBtn.setTextSize(13);
        pullBtn.setOnClickListener(new View.OnClickListener() {
            public void onClick(View v) { pullSubs(); }
        });
        row.addView(addBtn, new LinearLayout.LayoutParams(0, -2, 1f));
        LinearLayout.LayoutParams pp = new LinearLayout.LayoutParams(0, -2, 1f);
        pp.leftMargin = dp(8);
        row.addView(pullBtn, pp);
        card.addView(row, wrapTop(8));

        LinearLayout row2 = new LinearLayout(this);
        row2.setOrientation(LinearLayout.HORIZONTAL);
        importSubBtn = new Button(this);
        importSubBtn.setText("导入订阅");
        importSubBtn.setTextSize(13);
        importSubBtn.setOnClickListener(new View.OnClickListener() {
            public void onClick(View v) { pickFile(REQ_SUB_IMPORT); }
        });
        exportSubBtn = new Button(this);
        exportSubBtn.setText("导出订阅");
        exportSubBtn.setTextSize(13);
        exportSubBtn.setOnClickListener(new View.OnClickListener() {
            public void onClick(View v) { exportSubs(); }
        });
        row2.addView(importSubBtn, new LinearLayout.LayoutParams(0, -2, 1f));
        LinearLayout.LayoutParams ep2 = new LinearLayout.LayoutParams(0, -2, 1f);
        ep2.leftMargin = dp(8);
        row2.addView(exportSubBtn, ep2);
        card.addView(row2, wrapTop(8));

        subStatus = new TextView(this);
        subStatus.setText("");
        subStatus.setTextColor(DIM);
        subStatus.setTextSize(12);
        subStatus.setPadding(0, dp(8), 0, 0);
        card.addView(subStatus);

        subList = new LinearLayout(this);
        subList.setOrientation(LinearLayout.VERTICAL);
        p.addView(card, new LinearLayout.LayoutParams(-1, -2));
        p.addView(subList, new LinearLayout.LayoutParams(-1, 0, 1f));
        return p;
    }

    private LinearLayout.LayoutParams wrapTop(int dp) {
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(-1, -2);
        lp.topMargin = dp(dp);
        return lp;
    }

    // ───────── 设置页 ─────────

    private View buildSetPage() {
        LinearLayout p = new LinearLayout(this);
        p.setOrientation(LinearLayout.VERTICAL);
        int pad = dp(14);
        p.setPadding(pad, 0, pad, 0);

        LinearLayout card = new LinearLayout(this);
        card.setOrientation(LinearLayout.VERTICAL);
        card.setBackgroundColor(CARD);
        card.setPadding(dp(12), dp(12), dp(12), dp(12));

        statText = new TextView(this);
        statText.setTextColor(TXT);
        statText.setTextSize(14);
        card.addView(statText);

        Button resetBtn = new Button(this);
        resetBtn.setText("恢复内置订阅");
        resetBtn.setTextSize(13);
        resetBtn.setOnClickListener(new View.OnClickListener() {
            public void onClick(View v) { resetSubs(); }
        });
        Button clearBtn = new Button(this);
        clearBtn.setText("清空订阅");
        clearBtn.setTextSize(13);
        clearBtn.setOnClickListener(new View.OnClickListener() {
            public void onClick(View v) { clearSubs(); }
        });
        card.addView(resetBtn, wrapTop(12));
        card.addView(clearBtn, wrapTop(8));

        TextView note = new TextView(this);
        note.setText("说明：本应用只测速、不接管系统流量。\n拉取订阅与测速都需手动触发，不操作就不会联网；排名导出后可导入加速器。");
        note.setTextColor(DIM);
        note.setTextSize(12);
        note.setLineSpacing(dp(3), 1f);
        card.addView(note, wrapTop(14));

        TextView ver = new TextView(this);
        String verName = "未知";
        try { verName = getPackageManager().getPackageInfo(getPackageName(), 0).versionName; } catch (Exception ignored) {}
        ver.setText("版本 " + verName);
        ver.setTextColor(DIM);
        ver.setTextSize(12);
        card.addView(ver, wrapTop(12));

        p.addView(card, new LinearLayout.LayoutParams(-1, -2));
        return p;
    }

    // ───────── 订阅数据读写（都交给引擎） ─────────

    private void loadSubList() {
        runEngine(new String[]{engineExe(), "-sub", "list", "-data", dataDir(), "-work", workDir.getAbsolutePath()},
                new LineHandler() {
                    public void onLine(String line) {
                        if (!line.startsWith("{")) return;
                        try {
                            JSONObject o = new JSONObject(line);
                            if (!"subs".equals(o.optString("t"))) return;
                            final JSONArray items = o.optJSONArray("items");
                            ui.post(new Runnable() { public void run() { renderSubs(items); } });
                        } catch (Exception ignored) { }
                    }
                    public void onExit(int code) { }
                });
    }

    private void renderSubs(JSONArray items) {
        subList.removeAllViews();
        int n = items == null ? 0 : items.length();
        subStatus.setText(n == 0 ? "还没有订阅，先在上面填一条" : "共 " + n + " 条");
        for (int i = 0; i < n; i++) {
            JSONObject o = items.optJSONObject(i);
            if (o == null) continue;
            final int no = o.optInt("no");
            String kind = "daily".equals(o.optString("kind")) ? "每日" : "普通";
            String url = o.optString("url");

            LinearLayout row = new LinearLayout(this);
            row.setOrientation(LinearLayout.HORIZONTAL);
            row.setGravity(Gravity.CENTER_VERTICAL);
            row.setPadding(0, dp(5), 0, dp(5));

            TextView idx = cell(no + ".", 26, DIM, 12, false);
            TextView tag = cell(kind, 34, "每日".equals(kind) ? WARN : DIM, 11, false);
            TextView u = cell(url, 0, TXT, 12, false);
            u.setEllipsize(TextUtils.TruncateAt.MIDDLE);

            Button del = new Button(this);
            del.setText("删");
            del.setTextSize(11);
            del.setOnClickListener(new View.OnClickListener() {
                public void onClick(View v) { delSub(no); }
            });

            row.addView(idx);
            row.addView(tag);
            row.addView(u, new LinearLayout.LayoutParams(0, -2, 1f));
            row.addView(del, new LinearLayout.LayoutParams(dp(52), dp(34)));
            subList.addView(row, new LinearLayout.LayoutParams(-1, -2));
        }
    }

    private void addSub() {
        final String url = input.getText().toString().trim();
        if (TextUtils.isEmpty(url)) { toast("先填订阅链接"); return; }
        subStatus.setText("正在收录订阅…");
        runEngine(new String[]{engineExe(), "-sub", "add:" + url, "-data", dataDir(), "-work", workDir.getAbsolutePath()},
                new LineHandler() {
                    public void onLine(String line) {
                        if (!line.startsWith("{")) return;
                        try {
                            JSONObject o = new JSONObject(line);
                            final String t = o.optString("t");
                            final String msg = "error".equals(t) ? o.optString("msg")
                                    : ("added".equals(t) ? "已收录 · " + ("daily".equals(o.optString("kind")) ? "每日更新型" : "普通型") : "");
                            ui.post(new Runnable() { public void run() {
                                subStatus.setText(msg);
                                if ("added".equals(t)) input.setText("");
                                loadSubList();
                            }});
                        } catch (Exception ignored) { }
                    }
                    public void onExit(int code) { }
                });
    }

    private void delSub(int no) {
        runEngine(new String[]{engineExe(), "-sub", "del:" + no, "-data", dataDir(), "-work", workDir.getAbsolutePath()},
                new LineHandler() {
                    public void onLine(String line) {
                        if (!line.startsWith("{")) return;
                        try {
                            JSONObject o = new JSONObject(line);
                            final String msg = "deleted".equals(o.optString("t")) ? "已删除第 " + no + " 条"
                                    : o.optString("msg");
                            ui.post(new Runnable() { public void run() { subStatus.setText(msg); loadSubList(); } });
                        } catch (Exception ignored) { }
                    }
                    public void onExit(int code) { }
                });
    }

    private void pullSubs() {
        if (busy) return;
        busy = true;
        pullBtn.setEnabled(false);
        pullBtn.setText("拉取中…");
        bar.setProgress(0);
        subStatus.setText("正在拉取订阅…");
        runEngine(new String[]{engineExe(), "-sub", "pull", "-data", dataDir(),
                "-work", workDir.getAbsolutePath(), "-timeout", "25s"}, new LineHandler() {
            public void onLine(String line) {
                if (!line.startsWith("{")) return;
                try {
                    JSONObject o = new JSONObject(line);
                    String t = o.optString("t");
                    if ("pulled".equals(t)) {
                        final int total = o.optInt("total");
                        final JSONArray detail = o.optJSONArray("detail");
                        ui.post(new Runnable() { public void run() {
                            int okCnt = 0;
                            if (detail != null) for (int i = 0; i < detail.length(); i++) {
                                JSONObject d = detail.optJSONObject(i);
                                if (d != null && TextUtils.isEmpty(d.optString("error"))) okCnt++;
                            }
                            subStatus.setText("已拉到 " + total + " 个节点 · 订阅可用 " + okCnt + "/"
                                    + (detail == null ? 0 : detail.length()));
                        }});
                    } else if ("error".equals(t)) {
                        final String m = o.optString("msg");
                        ui.post(new Runnable() { public void run() { subStatus.setText("拉取失败：" + m); } });
                    }
                } catch (Exception ignored) { }
            }
            public void onExit(int code) {
                ui.post(new Runnable() { public void run() {
                    busy = false;
                    pullBtn.setEnabled(true);
                    pullBtn.setText("拉取订阅");
                }});
            }
        });
    }

    private void exportSubs() {
        runEngine(new String[]{engineExe(), "-sub", "export", "-data", dataDir(),
                "-work", workDir.getAbsolutePath(), "-out", outDir.getAbsolutePath()},
                new LineHandler() {
                    public void onLine(String line) {
                        if (!line.startsWith("{")) return;
                        try {
                            JSONObject o = new JSONObject(line);
                            if (!"subexport".equals(o.optString("t"))) return;
                            final File f = new File(o.optString("path"));
                            ui.post(new Runnable() { public void run() {
                                Intent i = new Intent(Intent.ACTION_SEND);
                                i.setType("text/plain");
                                i.putExtra(Intent.EXTRA_SUBJECT, "订阅清单");
                                i.putExtra(Intent.EXTRA_STREAM, Uri.fromFile(f));
                                startActivity(Intent.createChooser(i, "导出订阅"));
                            }});
                        } catch (Exception ignored) { }
                    }
                    public void onExit(int code) { }
                });
    }

    private void resetSubs() {
        runEngine(new String[]{engineExe(), "-sub", "reset", "-data", dataDir(), "-work", workDir.getAbsolutePath()},
                new LineHandler() {
                    public void onLine(String line) {
                        if (!line.startsWith("{")) return;
                        try {
                            JSONObject o = new JSONObject(line);
                            final String msg = "reset".equals(o.optString("t")) ? "已恢复内置 " + o.optInt("count") + " 条"
                                    : o.optString("msg");
                            ui.post(new Runnable() { public void run() { toast(msg); refreshStats(); } });
                        } catch (Exception ignored) { }
                    }
                    public void onExit(int code) { }
                });
    }

    private void clearSubs() {
        runEngine(new String[]{engineExe(), "-sub", "clear", "-data", dataDir(), "-work", workDir.getAbsolutePath()},
                new LineHandler() {
                    public void onLine(String line) {
                        if (!line.startsWith("{")) return;
                        try {
                            JSONObject o = new JSONObject(line);
                            final String msg = "cleared".equals(o.optString("t")) ? "订阅已清空" : o.optString("msg");
                            ui.post(new Runnable() { public void run() { toast(msg); refreshStats(); } });
                        } catch (Exception ignored) { }
                    }
                    public void onExit(int code) { }
                });
    }

    private void refreshStats() {
        runEngine(new String[]{engineExe(), "-sub", "list", "-data", dataDir(), "-work", workDir.getAbsolutePath()},
                new LineHandler() {
                    public void onLine(String line) {
                        if (!line.startsWith("{")) return;
                        try {
                            JSONObject o = new JSONObject(line);
                            if (!"subs".equals(o.optString("t"))) return;
                            final JSONArray items = o.optJSONArray("items");
                            ui.post(new Runnable() { public void run() {
                                int n = items == null ? 0 : items.length();
                                int daily = 0;
                                for (int i = 0; i < n; i++) {
                                    JSONObject d = items.optJSONObject(i);
                                    if (d != null && "daily".equals(d.optString("kind"))) daily++;
                                }
                                statText.setText("订阅共 " + n + " 条（每日 " + daily + " · 普通 " + (n - daily) + "）");
                            }});
                        } catch (Exception ignored) { }
                    }
                    public void onExit(int code) { }
                });
    }

    // ───────── 测速 ─────────

    private void start() {
        if (busy) return;
        rows.removeAllViews();
        exports.clear();
        selectedNames.clear();
        rowsData.clear();
        lastPass.clear();
        lastFail.clear();
        if (selectAllBox != null) selectAllBox.setChecked(false);
        busy = true;
        runBtn.setEnabled(false);
        runBtn.setText("测速中…");
        exportBtn.setEnabled(false);
        bar.setProgress(0);
        homeStatus.setText("启动内核…");

        List<String> cmd = new ArrayList<>();
        cmd.add(engineExe());
        cmd.add("-data"); cmd.add(dataDir());
        cmd.add("-out"); cmd.add(outDir.getAbsolutePath());
        cmd.add("-work"); cmd.add(workDir.getAbsolutePath());
        cmd.add("-core"); cmd.add(coreExe());
        cmd.add("-progress"); cmd.add("json");
        if (!TextUtils.isEmpty(pendingNodeFile)) {
            cmd.add("-in"); cmd.add(pendingNodeFile);
        }

        runEngine(cmd.toArray(new String[0]), new LineHandler() {
            public void onLine(String line) {
                if (!line.startsWith("{")) return;
                try {
                    final JSONObject o = new JSONObject(line);
                    String t = o.optString("t");
                    if ("node".equals(t)) {
                        final int no = o.optInt("no"), total = o.optInt("total");
                        final String name = o.optString("name");
                        final int reach = o.optInt("reach"), cover = o.optInt("cover");
                        final long kbps = o.optLong("kbps");
                        final String uri = o.optString("uri");
                        ui.post(new Runnable() { public void run() {
                            if (bar.getMax() != total) bar.setMax(total);
                            bar.setProgress(no);
                            homeStatus.setText("测 " + name + " · " + no + "/" + total);
                            String kb = cover > 0 ? (kbps + " KB/s") : "—";
                            RowEntry e = new RowEntry(name, reach + "站", kb, uri, reach, cover, reach > 0 ? OK : DIM, reach > 0, new boolean[SITE_KEYS.length]);
                            rowsData.add(e);
                            addRow(no, e);
                        }});
                    } else if ("filter".equals(t)) {
                        final int total = o.optInt("total"), alive = o.optInt("alive");
                        ui.post(new Runnable() { public void run() {
                            homeStatus.setText("端口预筛：" + total + " 条 → 可用 " + alive + " 条，开始测速…");
                            if (alive > 0) { bar.setMax(alive); bar.setProgress(0); }
                        }});
                    } else if ("done".equals(t)) {
                        final JSONArray pass = o.optJSONArray("pass");
                        final JSONArray fail = o.optJSONArray("fail");
                        final JSONArray paths = o.optJSONArray("paths");
                        ui.post(new Runnable() { public void run() {
                            renderRank(pass, fail);
                            if (paths != null) {
                                for (int i = 0; i < paths.length(); i++)
                                    exports.add(new File(paths.optString(i)));
                            }
                            exportBtn.setEnabled(!exports.isEmpty());
                            homeStatus.setText("完成：合格 " + (pass == null ? 0 : pass.length())
                                    + " / 不合格 " + (fail == null ? 0 : fail.length()));
                        }});
                    } else if ("error".equals(t)) {
                        final String m = o.optString("msg");
                        ui.post(new Runnable() { public void run() { homeStatus.setText("失败：" + m); } });
                    }
                } catch (Exception ignored) { }
            }
            public void onExit(int code) {
                ui.post(new Runnable() { public void run() {
                    busy = false;
                    runBtn.setEnabled(true);
                    runBtn.setText("测试一次");
                    if (homeStatus.getText().toString().startsWith("启动")) homeStatus.setText("已结束");
                }});
            }
        });
    }

    interface LineHandler {
        void onLine(String line);
        void onExit(int code);
    }

    private void runEngine(String[] cmd, final LineHandler h) {
        new Thread(new Runnable() {
            public void run() {
                try {
                    ProcessBuilder pb = new ProcessBuilder(cmd);
                    pb.directory(workDir);
                    pb.redirectErrorStream(true);
                    proc = pb.start();
                    BufferedReader r = new BufferedReader(new InputStreamReader(proc.getInputStream(), "UTF-8"));
                    String line;
                    while ((line = r.readLine()) != null) h.onLine(line.trim());
                    int code = proc.waitFor();
                    h.onExit(code);
                } catch (Exception e) {
                    final String m = e.toString();
                    ui.post(new Runnable() { public void run() { homeStatus.setText("出错：" + m); } });
                    h.onExit(2);
                }
            }
        }).start();
    }

    private String dataDir() { return getFilesDir().getAbsolutePath(); }
    private String engineExe() { return new File(getApplicationInfo().nativeLibraryDir, "libaespeed.so").getAbsolutePath(); }
    private String coreExe() { return new File(getApplicationInfo().nativeLibraryDir, "libmihomo.so").getAbsolutePath(); }

    private void renderRank(JSONArray pass, JSONArray fail) {
        rows.removeAllViews();
        rowsData.clear();
        lastPass.clear();
        lastFail.clear();
        selectedNames.clear();
        StringBuilder sb = new StringBuilder();
        int idx = 1;
        if (pass != null) {
            for (int i = 0; i < pass.length(); i++) {
                JSONObject o = pass.optJSONObject(i);
                if (o == null) continue;
                String name = o.optString("name");
                int reach = o.optInt("reach");
                int cover = o.optInt("cover");
                long kbps = o.optLong("kbps");
                String kb = cover > 0 ? (kbps + " KB/s") : "—";
                RowEntry e = new RowEntry(name, reach + "站", kb, o.optString("uri"), reach, cover, OK, true, parseSites(o.optJSONArray("sites")));
                rowsData.add(e);
                lastPass.add(e);
                addRow(idx++, e);
                sb.append(idx - 1).append(". ").append(name)
                        .append("  可达").append(reach).append("站  ").append(kb).append("\n");
            }
        }
        if (fail != null) {
            for (int i = 0; i < fail.length(); i++) {
                JSONObject o = fail.optJSONObject(i);
                if (o == null) continue;
                int reach = o.optInt("reach");
                RowEntry e = new RowEntry(o.optString("name"), reach + "站", "不合格", "", reach, 0, DIM, false, new boolean[SITE_KEYS.length]);
                rowsData.add(e);
                lastFail.add(e);
                addRow(0, e);
            }
        }
        lastRankText = sb.toString();
        refreshSelectAll();
    }

    private void renderRows() {
        rows.removeAllViews();
        int idx = 1;
        for (RowEntry e : rowsData) {
            addRow(e.ok ? idx++ : 0, e);
        }
    }

    private void addRow(int no, RowEntry e) {
        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setPadding(dp(4), dp(7), dp(4), dp(7));

        CheckBox box = new CheckBox(this);
        box.setEnabled(e.ok);
        box.setChecked(e.ok && selectedNames.contains(e.name));
        if (e.ok) {
            box.setOnCheckedChangeListener(new android.widget.CompoundButton.OnCheckedChangeListener() {
                public void onCheckedChanged(android.widget.CompoundButton b, boolean checked) {
                    if (checked) selectedNames.add(e.name);
                    else selectedNames.remove(e.name);
                    refreshSelectAll();
                }
            });
        }
        TextView n = cell(no > 0 ? String.valueOf(no) : "", 30, DIM, 12, false);
        TextView nm = cell(e.name, 0, TXT, 13, false);
        nm.setEllipsize(TextUtils.TruncateAt.END);
        TextView kv = cell(e.kb, 88, e.color, 12, true);

        LinearLayout sitesBox = new LinearLayout(this);
        sitesBox.setOrientation(LinearLayout.HORIZONTAL);
        for (int i = 0; i < SITE_KEYS.length; i++) {
            boolean on = e.sites != null && e.sites[i];
            TextView tag = cell(SITE_KEYS[i], 30, on ? OK : DIM, 11, on);
            tag.setGravity(Gravity.CENTER);
            tag.setBackgroundColor(on ? 0xFF143D20 : LINE);
            sitesBox.addView(tag);
        }

        row.addView(box, new LinearLayout.LayoutParams(dp(34), -2));
        row.addView(n);
        row.addView(nm, new LinearLayout.LayoutParams(0, -2, 1f));
        row.addView(sitesBox);
        row.addView(kv);

        View line = new View(this);
        line.setBackgroundColor(LINE);

        rows.addView(row, new LinearLayout.LayoutParams(-1, -2));
        rows.addView(line, new LinearLayout.LayoutParams(-1, dp(1)));
    }

    private void refreshSelectAll() {
        if (selectAllBox == null) return;
        int ok = 0, sel = 0;
        for (RowEntry e : rowsData) {
            if (!e.ok) continue;
            ok++;
            if (selectedNames.contains(e.name)) sel++;
        }
        suppressAllListener = true;
        selectAllBox.setChecked(ok > 0 && sel == ok);
        suppressAllListener = false;
    }

    // 从最近一轮落盘的 rank-*.json 恢复结果，避免 Activity 重建/回页后界面空表。
    private void restoreLastResult() {
        File[] fs = outDir.listFiles();
        if (fs == null) return;
        File best = null;
        for (File f : fs) {
            String n = f.getName();
            if (n.startsWith("rank-") && n.endsWith(".json") && !n.equals("rank-latest.txt")) {
                if (best == null || f.lastModified() > best.lastModified()) best = f;
            }
        }
        if (best == null) return;
        try {
            InputStream in = new FileInputStream(best);
            String js = readAll(in);
            in.close();
            JSONObject o = new JSONObject(js);
            JSONArray pass = o.optJSONArray("pass");
            JSONArray fail = o.optJSONArray("fail");
            rowsData.clear();
            lastPass.clear();
            lastFail.clear();
            selectedNames.clear();
            if (pass != null) {
                for (int i = 0; i < pass.length(); i++) {
                    JSONObject e = pass.optJSONObject(i);
                    if (e == null) continue;
                    int reach = e.optInt("reach"), cover = e.optInt("cover");
                    long kbs = e.optLong("kbs");
                    String kb = cover > 0 ? (kbs + " KB/s") : "—";
                    RowEntry r = new RowEntry(e.optString("name"), reach + "站", kb, e.optString("uri"), reach, cover, OK, true, parseSites(e.optJSONArray("sites")));
                    rowsData.add(r);
                    lastPass.add(r);
                }
            }
            if (fail != null) {
                for (int i = 0; i < fail.length(); i++) {
                    JSONObject e = fail.optJSONObject(i);
                    if (e == null) continue;
                    int reach = e.optInt("reach");
                    RowEntry r = new RowEntry(e.optString("name"), reach + "站", "不合格", "", reach, 0, DIM, false, new boolean[SITE_KEYS.length]);
                    rowsData.add(r);
                    lastFail.add(r);
                }
            }
            exports.clear();
            String base = best.getName().replace(".json", "");
            for (String ext : new String[]{".csv", ".json"}) {
                File f = new File(outDir, base + ext);
                if (f.exists()) exports.add(f);
            }
            File latest = new File(outDir, "rank-latest.txt");
            if (latest.exists()) exports.add(latest);
            exportBtn.setEnabled(!exports.isEmpty());
            homeStatus.setText("已恢复最近结果：合格 " + lastPass.size() + " / 不合格 " + lastFail.size());
            renderRows();
            refreshSelectAll();
            // 复位测速按钮态：恢复旧结果后不能卡在禁用的"测速中…"。
            busy = false;
            runBtn.setEnabled(true);
            runBtn.setText("测试一次");
        } catch (Exception e) {
            toast("恢复结果失败：" + e.getMessage());
        }
    }

    private String readAll(InputStream in) throws Exception {
        InputStreamReader r = new InputStreamReader(in, "UTF-8");
        StringBuilder sb = new StringBuilder();
        char[] buf = new char[8192];
        int k;
        while ((k = r.read(buf)) > 0) sb.append(buf, 0, k);
        return sb.toString();
    }

    // 勾选批量导出：把选中合格节点的标准代理链接逐行写成一个 TXT 文件。
    // 保存文件夹由用户在系统目录选择器里选，不写死应用目录；不是分享一段排名文字。
    private void export() {
        List<RowEntry> chosen = new ArrayList<>();
        for (RowEntry e : rowsData) {
            if (e.ok && selectedNames.contains(e.name)) chosen.add(e);
        }
        if (chosen.isEmpty()) {
            toast("先勾选要导出的节点");
            return;
        }
        StringBuilder body = new StringBuilder();
        int kept = 0, noUri = 0;
        for (RowEntry e : chosen) {
            if (TextUtils.isEmpty(e.uri)) { noUri++; continue; }
            body.append(e.uri).append("\n");
            kept++;
        }
        if (kept == 0) {
            toast("所选节点没有可导出的链接");
            return;
        }
        pendingExportBody = body.toString();
        pendingExportCount = kept;
        pendingNoUri = noUri;
        Intent i = new Intent(Intent.ACTION_OPEN_DOCUMENT_TREE);
        i.addCategory(Intent.CATEGORY_DEFAULT);
        i.addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION | Intent.FLAG_GRANT_WRITE_URI_PERMISSION);
        try {
            startActivityForResult(i, REQ_DIR_PICK);
        } catch (Exception e) {
            toast("系统没有可用的目录选择器");
        }
    }

    // ───────── 文件选择（订阅 / 节点共用） ─────────

    private void pickFile(int reqCode) {
        Intent i = new Intent(Intent.ACTION_OPEN_DOCUMENT);
        i.addCategory(Intent.CATEGORY_OPENABLE);
        i.setType("*/*");
        try {
            startActivityForResult(i, reqCode);
        } catch (Exception e) {
            toast("系统没有可用的文件选择器");
        }
    }

    @Override
    protected void onActivityResult(int reqCode, int resultCode, Intent data) {
        super.onActivityResult(reqCode, resultCode, data);
        if (resultCode != RESULT_OK || data == null || data.getData() == null) return;
        Uri uri = data.getData();

        if (reqCode == REQ_DIR_PICK) {
            writeExportToDir(uri);
            return;
        }

        try {
            File copy = new File(getFilesDir(), reqCode == REQ_SUB_IMPORT ? "import-sub.txt" : "import-node.txt");
            InputStream in = getContentResolver().openInputStream(uri);
            OutputStream out = new FileOutputStream(copy);
            byte[] buf = new byte[8192];
            int n;
            while ((n = in.read(buf)) > 0) out.write(buf, 0, n);
            in.close(); out.close();
            if (reqCode == REQ_SUB_IMPORT) {
                runEngine(new String[]{engineExe(), "-sub", "import:" + copy.getAbsolutePath(),
                        "-data", dataDir(), "-work", workDir.getAbsolutePath()}, new LineHandler() {
                    public void onLine(String line) {
                        if (!line.startsWith("{")) return;
                        try {
                            JSONObject o = new JSONObject(line);
                            final String msg = "subimport".equals(o.optString("t")) ? "导入 " + o.optInt("added") + " 条"
                                    : o.optString("msg");
                            ui.post(new Runnable() { public void run() { toast(msg); loadSubList(); } });
                        } catch (Exception ignored) { }
                    }
                    public void onExit(int code) { }
                });
            } else {
                pendingNodeFile = copy.getAbsolutePath();
                toast("已选节点文件，点「测试一次」测速");
                switchPage(PAGE_HOME);
            }
        } catch (Exception e) {
            toast("读取文件失败：" + e.getMessage());
        }
    }

    // 把暂存的链接列表写进用户所选目录下的 TXT 文件。
    // createDocument 需要父文档 Uri：tree Uri 是 content://…/tree/xxx，必须先用
    // getTreeDocumentId + buildDocumentUriUsingTree 还原成父文档 Uri，直接传 tree 会被系统 Provider 拒收。
    private void writeExportToDir(Uri tree) {
        try {
            getContentResolver().takePersistableUriPermission(tree,
                    Intent.FLAG_GRANT_READ_URI_PERMISSION | Intent.FLAG_GRANT_WRITE_URI_PERMISSION);
            String docId = DocumentsContract.getTreeDocumentId(tree);
            Uri parent = DocumentsContract.buildDocumentUriUsingTree(tree, docId);
            String stamp = new SimpleDateFormat("HHmm", Locale.getDefault()).format(new Date());
            String name = "nodes-" + stamp + ".txt";
            Uri doc = DocumentsContract.createDocument(getContentResolver(), parent, "text/plain", name);
            if (doc == null) throw new IllegalStateException("创建文档失败（Provider 返回空）");
            OutputStream os = getContentResolver().openOutputStream(doc);
            if (os == null) throw new IllegalStateException("无法打开输出流");
            os.write(pendingExportBody.getBytes("UTF-8"));
            os.close();
            String msg = "已导出 " + pendingExportCount + " 条 → " + name;
            if (pendingNoUri > 0) msg += "（" + pendingNoUri + " 条无链接已跳过）";
            toast(msg);
            pendingExportBody = "";
            pendingExportCount = 0;
            pendingNoUri = 0;
        } catch (Exception e) {
            toast("导出失败：" + e.getClass().getSimpleName() + " " + e.getMessage());
        }
    }

    private TextView cell(String text, int width, int color, int sp, boolean bold) {
        TextView t = new TextView(this);
        t.setText(text);
        t.setTextColor(color);
        t.setTextSize(sp);
        t.setSingleLine(true);
        if (bold) t.setTypeface(Typeface.DEFAULT_BOLD);
        if (width > 0) t.setWidth(dp(width));
        t.setGravity(Gravity.CENTER_VERTICAL);
        return t;
    }

    private void toast(String m) { Toast.makeText(this, m, Toast.LENGTH_SHORT).show(); }

    private int dp(int v) {
        return (int) TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, v, getResources().getDisplayMetrics());
    }

    @Override
    protected void onDestroy() {
        super.onDestroy();
        if (proc != null) { try { proc.destroy(); } catch (Exception ignored) { } }
    }
}

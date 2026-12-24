using System.Diagnostics;
using H.NotifyIcon;
using Microsoft.UI.Dispatching;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Input;
using Microsoft.UI.Xaml.Media;
using Microsoft.Windows.AppNotifications;
using Windows.ApplicationModel;
using Windows.Graphics;

namespace KyDrive;

// The KyDrive window and tray icon: link this computer, then choose workspaces, answer held
// deletes, see conflicts and unlink. Everything shown comes from the core, as plain text.
sealed class MainWindow : Window
{
    CoreClient core = new(Paths.SocketPath());
    Warnings warnings = new();
    readonly DispatcherQueue ui;
    readonly DispatcherQueueTimer poll;
    readonly TaskbarIcon tray;
    readonly ToggleMenuFlyoutItem pauseItem = new() { Text = "Pause syncing" };
    readonly bool notifications;
    Status? status;
    string coreError = "", actionError = "", heldKey = "", conflictKey = "";
    bool busy, linking, shown, wasLinked, quitting;
    DateTime started; // when this app last started the core
    DateTime quitAsked; // when an older core was last asked to quit
    string? quitVersion; // an older core that quit; if it answers again, it is the one on disk
    DateTime unversionedEnded; // when an unversioned (0.6.0) core was ended here
    bool olderRunning; // an unversioned core could not be ended

    readonly InfoBar errorBar = new() { Severity = InfoBarSeverity.Error, IsClosable = false };
    readonly StackPanel accountsPanel = new() { Spacing = 8 };
    bool addingAccount;
    int actions;
    string accountsKey = "";
    readonly StackPanel linkForm = new() { Spacing = 12 };
    readonly TextBox server = new() { Header = Brand.Name + " address", PlaceholderText = "https://drive.example.com" };
    readonly TextBox deviceName = new() { Header = "Computer name", PlaceholderText = "This computer's name" };
    readonly Button linkButton = new();
    readonly Button cancelLink;
    // Signed out: sign in again to the same account; the workspaces stay.
    readonly StackPanel signInPanel = new() { Spacing = 12 };
    readonly Button signInButton = new();
    readonly Button cancelSignIn;
    readonly Button signInUnlink;
    // Start at login: off until the user turns it on. The MSIX has a StartupTask; the zip a Run value.
    readonly CheckBox startAtLogin = new() { Content = "Start at login" };
    readonly RunKey runKey = new(Path.Join(AppContext.BaseDirectory, "KyDrive.exe"));
    readonly bool packaged = Packaged();
    readonly StackPanel linked = new() { Spacing = 12 };
    readonly TextBlock serverText = Plain("");
    readonly TextBlock stateText = Plain("");
    readonly Button pauseButton = new();
    readonly StackPanel held = new() { Spacing = 8 };
    readonly StackPanel choices = new();
    readonly Button apply;
    readonly TextBlock conflictsHeading = Heading("Conflicts and kept files", Visibility.Collapsed);
    readonly StackPanel conflicts = new() { Spacing = 4 };

    public MainWindow(bool notifications)
    {
        this.notifications = notifications;
        ui = DispatcherQueue;
        Title = Brand.Name;
        SystemBackdrop = new MicaBackdrop();
        AppWindow.SetIcon(Path.Join(AppContext.BaseDirectory, "Assets", "kydrive.ico"));
        AppWindow.Resize(new SizeInt32(560, 760));
        // Closing hides to the tray; Quit in the tray menu exits.
        AppWindow.Closing += (w, e) =>
        {
            if (quitting)
                return;
            e.Cancel = true;
            w.Hide();
        };

        server.TextChanged += (_, _) => Render();
        linkButton.Click += (_, _) => WaitForBrowser(async c => {
            var add = addingAccount;
            core = await c.SubmitLink(server.Text, deviceName.Text, add); addingAccount = false;
            if (add) ResetAccount();
        });
        cancelLink = Act("Cancel", () => Run(c => c.CancelLink()));
        linkForm.Children.Add(server);
        linkForm.Children.Add(deviceName);
        linkForm.Children.Add(Row(linkButton, cancelLink));

        signInButton.Click += (_, _) => WaitForBrowser(c => c.SignIn());
        cancelSignIn = Act("Cancel", () => Run(c => c.CancelLink()));
        signInUnlink = Act("Unlink…", ConfirmUnlink);
        signInPanel.Children.Add(Plain(Brand.Name + " no longer accepts this computer's sign-in. Sign in again with the same account to keep syncing your workspaces."));
        signInPanel.Children.Add(Row(signInButton, cancelSignIn, signInUnlink));

        startAtLogin.Click += (_, _) => SetStartAtLogin(startAtLogin.IsChecked == true);
        Activated += (_, _) => _ = ShowStartAtLogin();

        pauseButton.Click += (_, _) => TogglePause();
        var actions = Row(Act("Open folder", OpenFolder), Act("Open in browser", OpenInBrowser), pauseButton, Act("Unlink…", ConfirmUnlink));
        apply = Act("Apply", () => Run(c => c.Choose(Chosen()), reload: true));
        var reload = Act("Reload", LoadWorkspaces);
        foreach (var e in new UIElement[] { serverText, stateText, actions, held, Heading("Workspaces on this computer"), choices,
                     Plain("Unchecking a workspace removes its files from this computer. Edits that never uploaded are kept in the Unsynced folder."),
                     Row(apply, reload), conflictsHeading, conflicts })
            linked.Children.Add(e);

        var page = new StackPanel { Spacing = 16, Padding = new Thickness(24) };
        page.Children.Add(errorBar);
        page.Children.Add(accountsPanel);
        page.Children.Add(signInPanel);
        page.Children.Add(linkForm);
        page.Children.Add(linked);
        page.Children.Add(startAtLogin);
        Content = new ScrollViewer { Content = page };

        pauseItem.Command = Command(TogglePause);
        var menu = new MenuFlyout();
        menu.Items.Add(new MenuFlyoutItem { Text = "Open " + Brand.Name, Command = Command(Reveal) });
        menu.Items.Add(new MenuFlyoutItem { Text = "Open KyDrive folder", Command = Command(OpenFolder) });
        menu.Items.Add(new MenuFlyoutItem { Text = "Open in browser", Command = Command(OpenInBrowser) });
        menu.Items.Add(pauseItem);
        menu.Items.Add(new MenuFlyoutSeparator());
        menu.Items.Add(new MenuFlyoutItem { Text = "Quit", Command = Command(Quit) });
        tray = new TaskbarIcon
        {
            ToolTipText = Brand.Name,
            Icon = new System.Drawing.Icon(Path.Join(AppContext.BaseDirectory, "Assets", "kydrive.ico")),
            ContextFlyout = menu,
            ContextMenuMode = ContextMenuMode.PopupMenu,
            LeftClickCommand = Command(Reveal),
            NoLeftClickDelay = true,
        };
        tray.ForceCreate(enablesEfficiencyMode: false);

        poll = ui.CreateTimer();
        poll.Interval = TimeSpan.FromSeconds(3);
        poll.Tick += (_, _) => _ = Refresh();
        poll.Start();
        Render();
        _ = Refresh();
        _ = ShowStartAtLogin();
    }

    // Safe from any thread.
    public void Reveal() => ui.TryEnqueue(() =>
    {
        AppWindow.Show();
        Activate();
    });

    async Task Refresh()
    {
        if (busy)
            return;
        busy = true;
        try
        {
            var accounts = await core.Accounts();
            var next = core.ForAccounts(accounts);
            if (!ReferenceEquals(next, core) && !linking) {
                core = next; ResetAccount();
            }
            var selected = core;
            status = await selected.Status();
            if (!ReferenceEquals(selected,core)) return;
            RenderAccounts(accounts);
            coreError = "";
            var quitNow = false;
            // An older core (from before an upgrade) is asked to quit, at most once a minute; it
            // refuses while it syncs. The next poll finds none and starts this build's core.
            // One that comes back after quitting (an older KyDrive still running started it again)
            // is asked again only every 10 minutes, once the user may have quit that KyDrive.
            if (Upgrade.Older(status.Version, typeof(MainWindow).Assembly.GetName().Version!)
                && DateTime.UtcNow - quitAsked > TimeSpan.FromMinutes(status.Version != quitVersion ? 1 : 10))
            {
                quitAsked = DateTime.UtcNow;
                try
                {
                    await core.Quit();
                    quitVersion = status.Version;
                    quitNow = true; // gone; the next poll sees who answers
                    started = DateTime.MinValue;
                }
                catch (CoreException)
                {
                    // Refused while it syncs: asked again in a minute.
                }
            }
            // Q8: the released 0.6.0 core reports no version and cannot quit. While idle it is
            // ended, once; if none could be, or one still answers a minute later, the user is told.
            if (string.IsNullOrEmpty(status.Version) && !olderRunning && status.State != "syncing")
            {
                if (unversionedEnded == default)
                {
                    unversionedEnded = DateTime.UtcNow;
                    var bundled = Path.Join(AppContext.BaseDirectory, "kydrive-sync.exe");
                    olderRunning = !(await core.PeerProcessId() is int pid && await Task.Run(() => Upgrade.EndCore(pid, bundled)));
                    started = DateTime.MinValue;
                }
                else if (DateTime.UtcNow - unversionedEnded > TimeSpan.FromMinutes(1))
                    olderRunning = true;
            }
            if (olderRunning && string.IsNullOrEmpty(status.Version))
                coreError = Upgrade.OlderRunning;
            // An older core that answers again after quitting was started by an older KyDrive
            // still running (unzipped elsewhere): only the user can quit that one.
            if (!quitNow && status.Version == quitVersion && Upgrade.Older(status.Version, typeof(MainWindow).Assembly.GetName().Version!))
                coreError = $"An older {Brand.Name} ({status.Version}) is still running. Quit it from its tray icon to finish the upgrade.";
            var issues = await selected.Conflicts();
            var activity = await selected.Activity(warnings.After);
            if (!ReferenceEquals(selected,core)) return;
            RenderConflicts(issues);
            foreach (var message in warnings.Next(activity))
                Notify(message);
            if (status.Linked != wasLinked)
            {
                wasLinked = status.Linked;
                choices.Children.Clear();
                if (wasLinked)
                    LoadWorkspaces();
            }
            // Start in the tray once linked; show the window to link.
            if (!shown && !status.Linked)
                Reveal();
            shown = true;
        }
        catch (CoreNotRunningException e)
        {
            coreError = e.Message;
            // Nothing listening: start the bundled core, at most once a minute; the next poll retries.
            if (DateTime.UtcNow - started > TimeSpan.FromMinutes(1))
            {
                started = DateTime.UtcNow;
                StartCore();
            }
            else if (!shown)
            {
                shown = true;
                Reveal();
            }
        }
        catch (CoreException e)
        {
            coreError = e.Message;
        }
        finally
        {
            busy = false;
            Render();
        }
    }


    void ResetAccount()
    {
        warnings = new Warnings(); wasLinked = false;
        choices.Children.Clear(); conflicts.Children.Clear(); held.Children.Clear();
        heldKey = conflictKey = "";
    }

    void RenderAccounts(DriveAccount[] accounts)
    {
        var key = (status?.AccountID ?? "") + string.Join("|", accounts.Select(a => a.ID + a.Label));
        if (key == accountsKey) return;
        accountsKey = key; accountsPanel.Children.Clear();
        if (accounts.Length == 0) return;
        accountsPanel.Children.Add(Heading("Accounts"));
        foreach (var account in accounts)
            accountsPanel.Children.Add(Act(account.Label + (status?.AccountID == account.ID ? " (selected)" : ""), () => {
                if (linking || busy || actions > 0) return;
                core = core.ForAccount(account.ID); addingAccount = false; ResetAccount(); _ = Refresh();
            }));
        accountsPanel.Children.Add(Act("Add account", () => { if (!linking) { addingAccount = !addingAccount; Render(); } }));
    }

    void Render()
    {
        var s = status;
        var isLinked = s?.Linked == true;
        var error = coreError != "" ? coreError : actionError != "" ? actionError : s?.Error ?? "";
        errorBar.Message = error;
        errorBar.IsOpen = error != "";
        var waits = s?.FilesWait == true && error == s.Error;
        if (waits != (errorBar.ActionButton != null))
            errorBar.ActionButton = waits ? Act("Keep the files", () => Run(c => c.KeepFiles())) : null;

        var signedOut = s?.State == "signed_out" && !string.IsNullOrEmpty(s.Server);
        signInPanel.Visibility = Show(signedOut);
        signInButton.Content = linking ? "Waiting for approval in your browser…" : "Sign in again";
        signInButton.IsEnabled = !linking;
        signInUnlink.Visibility = Show(!isLinked);
        linkForm.Visibility = Show(addingAccount || (s != null && !isLinked && !signedOut));
        server.IsEnabled = deviceName.IsEnabled = !linking;
        linkButton.Content = linking ? "Waiting for approval in your browser…" : "Link";
        linkButton.IsEnabled = !linking && server.Text.Trim() != "";
        cancelLink.Visibility = cancelSignIn.Visibility = Show(linking);
        // An empty list is one that did not load: applying it would remove every workspace.
        apply.IsEnabled = choices.Children.Count > 0;

        linked.Visibility = Show(isLinked);
        // A core that stopped answering never shows its last state.
        tray.ToolTipText = coreError != "" ? Brand.Name + ": not running" : isLinked ? Brand.Name + ": " + s!.State : Brand.Name + ": not linked";
        if (s == null)
            return;
        serverText.Text = s.Server ?? "";
        stateText.Text = "Status: " + s.State + (s.Paused ? ", paused" : "");
        pauseButton.Content = s.Paused ? "Resume" : "Pause";
        pauseItem.IsChecked = s.Paused;
        RenderHeld(s.Workspaces ?? []);
    }

    // The large-delete guard: deletes wait here until the user answers.
    void RenderHeld(WorkspaceStatus[] workspaces)
    {
        var waiting = workspaces.Where(w => w.HeldDeletes > 0 || w.AccessCheck || w.StaysText() != "").ToList();
        var key = string.Join("\n", waiting);
        if (key == heldKey)
            return;
        heldKey = key;
        held.Children.Clear();
        foreach (var w in waiting.Where(w => w.AccessCheck))
            held.Children.Add(new InfoBar
            {
                Severity = InfoBarSeverity.Warning,
                IsOpen = true,
                IsClosable = false,
                Message = w.AccessCheckText(),
            });
        foreach (var w in waiting.Where(w => w.StaysText() != ""))
            held.Children.Add(new InfoBar
            {
                Severity = InfoBarSeverity.Warning,
                IsOpen = true,
                IsClosable = false,
                Message = w.StaysText(),
            });
        foreach (var w in waiting.Where(w => w.HeldDeletes > 0))
            held.Children.Add(new InfoBar
            {
                Severity = InfoBarSeverity.Warning,
                IsOpen = true,
                IsClosable = false,
                Message = w.HeldText(),
                Content = Row(Act(w.HeldReplaced ? "Use what is here" : "Delete from " + Brand.Name + " too", () => Run(c => c.ConfirmDeletes(w.ID, w.HeldQuestion, true))),
                              Act(w.HeldReplaced ? "Restore from " + Brand.Name : "Restore them", () => Run(c => c.ConfirmDeletes(w.ID, w.HeldQuestion, false)))),
            });
    }

    void RenderConflicts(Issue[] issues)
    {
        var key = string.Join("\n", issues);
        if (key == conflictKey)
            return;
        conflictKey = key;
        conflictsHeading.Visibility = Show(issues.Length > 0);
        conflicts.Children.Clear();
        foreach (var i in issues)
            conflicts.Children.Add(Plain($"{i.Path} — {i.Detail}"));
    }

    async void LoadWorkspaces()
    {
        var selected = core;
        try
        {
            var list = await selected.Workspaces();
            if (!ReferenceEquals(selected, core)) return;
            actionError = "";
            choices.Children.Clear();
            // The name sits in its own TextBlock: plain text whatever it contains.
            foreach (var c in list)
                choices.Children.Add(new CheckBox { Content = Plain(c.Name), IsChecked = c.Chosen, Tag = c.ID });
        }
        catch (CoreException e)
        {
            actionError = e.Message;
        }
        Render();
    }

    IEnumerable<string> Chosen() =>
        choices.Children.OfType<CheckBox>().Where(b => b.IsChecked == true).Select(b => (string)b.Tag).ToList();

    async void Run(Func<CoreClient, Task> call, bool reload = false)
    {
        actions++;
        try
        {
            await call(core);
            actionError = "";
        }
        catch (CoreException e)
        {
            actionError = e.Message;
        }
        // After a failure the list keeps the user's choice and the error stays up.
        actions--;
        if (reload && actionError == "")
            LoadWorkspaces();
        await Refresh();
    }

    // Link or SignIn: the core opens the browser; this returns once the user approves there.
    async void WaitForBrowser(Func<CoreClient, Task> call)
    {
        linking = true;
        Render();
        try
        {
            await call(core);
            actionError = "";
        }
        catch (CoreException e)
        {
            actionError = e.Message;
        }
        linking = false;
        await Refresh();
    }

    static bool Packaged()
    {
        try
        {
            return Package.Current != null;
        }
        catch (InvalidOperationException)
        {
            return false; // the zip build has no package identity
        }
    }

    async Task<bool> StartsAtLogin()
    {
        if (!packaged)
        {
            runKey.Adopt();
            return runKey.Enabled;
        }
        var task = await StartupTask.GetAsync("KyDriveStartup");
        return task.State is StartupTaskState.Enabled or StartupTaskState.EnabledByPolicy;
    }

    // The checkbox shows the real state, which Task Manager or a policy can change.
    async Task ShowStartAtLogin()
    {
        try
        {
            startAtLogin.IsChecked = await StartsAtLogin();
        }
        catch (Exception e)
        {
            startAtLogin.IsEnabled = false;
            actionError = "Start at login is not available: " + e.Message;
            Render();
        }
    }

    async void SetStartAtLogin(bool on)
    {
        try
        {
            actionError = "";
            if (!packaged)
                runKey.Set(on);
            else if (!on)
                (await StartupTask.GetAsync("KyDriveStartup")).Disable();
            else
                actionError = await (await StartupTask.GetAsync("KyDriveStartup")).RequestEnableAsync() switch
                {
                    StartupTaskState.DisabledByUser => $"Start at login was turned off in Task Manager; turn {Brand.Name} on in Settings > Apps > Startup.",
                    StartupTaskState.DisabledByPolicy => $"Your organisation does not allow {Brand.Name} to start at login.",
                    _ => "",
                };
        }
        catch (Exception e)
        {
            actionError = "Could not change Start at login: " + e.Message;
        }
        await ShowStartAtLogin();
        Render();
    }

    void TogglePause() => Run(c => c.Pause(!(status?.Paused ?? false)));

    async void ConfirmUnlink()
    {
        var removeFiles = new CheckBox { Content = Plain("Also remove " + Brand.Name + " files from this computer (unuploaded edits are kept in Unsynced)") };
        var body = new StackPanel { Spacing = 12 };
        body.Children.Add(Plain(Brand.Name + " stops syncing and this computer is revoked on the server."));
        body.Children.Add(removeFiles);
        var dialog = new ContentDialog
        {
            Title = "Unlink this computer?",
            Content = body,
            PrimaryButtonText = "Unlink",
            CloseButtonText = "Cancel",
            DefaultButton = ContentDialogButton.Close,
            XamlRoot = this.Content.XamlRoot,
        };
        if (await dialog.ShowAsync() == ContentDialogResult.Primary)
            Run(c => c.Unlink(removeFiles.IsChecked == true));
    }

    // Explorer by full path (never a search of the working directory), given only an existing
    // absolute directory, so a path from the core cannot run anything.
    void OpenFolder()
    {
        var root = status?.Root;
        if (string.IsNullOrEmpty(root) || !Path.IsPathFullyQualified(root) || !Directory.Exists(root))
            return;
        var explorer = new ProcessStartInfo(Path.Join(Environment.GetFolderPath(Environment.SpecialFolder.Windows), "explorer.exe"));
        explorer.ArgumentList.Add(root);
        Process.Start(explorer)?.Dispose();
    }

    async void OpenInBrowser()
    {
        if (Safe.WebUri(status?.Server) is { } uri)
            await Windows.System.Launcher.LaunchUriAsync(uri);
    }

    // The core ships beside the app and runs per user, in the background, after the app quits.
    static void StartCore()
    {
        var exe = Path.Join(AppContext.BaseDirectory, "kydrive-sync.exe");
        if (File.Exists(exe))
            Process.Start(new ProcessStartInfo(exe) { UseShellExecute = false, CreateNoWindow = true, WorkingDirectory = AppContext.BaseDirectory })?.Dispose();
    }

    void Notify(string message)
    {
        if (notifications)
            AppNotificationManager.Default.Show(new AppNotification(Safe.ToastXml(Brand.Name, message)));
    }

    void Quit()
    {
        quitting = true;
        poll.Stop();
        tray.Dispose();
        Close();
        Application.Current.Exit();
    }

    // Tray menu commands may arrive off the UI thread.
    XamlUICommand Command(Action action)
    {
        var c = new XamlUICommand();
        c.ExecuteRequested += (_, _) => ui.TryEnqueue(() => action());
        return c;
    }

    static TextBlock Plain(string text) => new() { Text = text, TextWrapping = TextWrapping.Wrap };

    static TextBlock Heading(string text, Visibility visibility = Visibility.Visible) =>
        new() { Text = text, Style = (Style)Application.Current.Resources["SubtitleTextBlockStyle"], Visibility = visibility };

    static Button Act(string label, Action click)
    {
        var b = new Button { Content = label };
        b.Click += (_, _) => click();
        return b;
    }

    static StackPanel Row(params UIElement[] items)
    {
        var row = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 8 };
        foreach (var i in items)
            row.Children.Add(i);
        return row;
    }

    static Visibility Show(bool visible) => visible ? Visibility.Visible : Visibility.Collapsed;
}

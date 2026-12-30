using System.Diagnostics;
using System.Net.Sockets;
using System.Text;
using System.Text.Json;

namespace KyDrive;

// Wire shapes of core/cmd/kydrive-sync/rpc.go and core/engine/db.go.
public sealed record Status(bool Linked, string? Server, string? DevicesURL, string? Root, string? State, string? Error,
    bool Paused, long LastSync, WorkspaceStatus[]? Workspaces, string? Version = null, string? AccountID = null,
    bool FilesWait = false); // a file removal waits for a folder that is not there; Error says which

public sealed record DriveAccount(string ID, string Server, string User, string OrgID)
{
    public string Label => User + " — " + Server + (string.IsNullOrEmpty(OrgID) ? "" : " — " + OrgID);
}

// HeldQuestion names the held deletes; ConfirmDeletes sends it back.
// AccessCheck: paused while access is checked, every file kept; Unuploaded: edits waiting.
public sealed record WorkspaceStatus(string ID, string Name, string Dir, int HeldDeletes, bool AccessCheck = false, int Unuploaded = 0, string? HeldQuestion = null, bool HeldReplaced = false, bool HeldMissing = false, bool Encrypted = false, int Unplaced = 0)
{
    // HeldReplaced: they are missing from, or changed in, folders that were replaced.
    // HeldMissing: the workspace folder itself is missing.
    public string HeldText() => HeldMissing
        ? $"The folder of {Name} is missing on this computer, with {HeldDeletes} items. If it is on a disk that is not connected, connect it."
        : HeldReplaced
        ? $"{HeldDeletes} items of {Name} are missing or changed, and a folder is not the one that was synced. If it is on a disk that is not connected, connect it."
        : $"{HeldDeletes} items were deleted from {Name} on this computer.";

    // What a paused workspace shows, so it is never taken for a synced one.
    public string AccessCheckText() =>
        $"Access to {Name} is being checked; syncing is paused and its files are kept." + Unuploaded switch
        {
            0 => "",
            1 => " 1 file added or edited here has not uploaded.",
            var n => $" {n} files added or edited here have not uploaded.",
        };

    // Encrypted: nothing of it syncs, every file stays. Unplaced: new files this disk cannot take.
    public string StaysText() => Encrypted
        ? $"{Name} is encrypted, and this app cannot sync encrypted files yet. Its files stay on this computer; nothing is sent or received." + Unuploaded switch
        {
            0 => "",
            1 => " 1 file added or edited here has not uploaded.",
            var n => $" {n} files added or edited here have not uploaded.",
        }
        : Unplaced switch
        {
            0 => "",
            1 => $"1 new file of {Name} is not here: this disk cannot store new files safely. Move the sync folder to another disk to get it.",
            var n => $"{n} new files of {Name} are not here: this disk cannot store new files safely. Move the sync folder to another disk to get them.",
        };
}

public sealed record Choice(string ID, string Name, string Kind, string Role, bool Chosen);

public sealed record Issue(long ID, string Workspace, string Path, string Kind, string Detail, long Created);

public sealed record Activity(long ID, long Created, string Level, string Message);

// After an upgrade the old core may still run: one older than this shell is replaced.
public static class Upgrade
{
    public static bool Older(string? core, Version shell) =>
        Version.TryParse(core, out var v) && Plain(v) < Plain(shell);

    public const string OlderRunning = "An older " + Brand.Name + " is still running. Log out and back in to finish the upgrade.";

    // Q8: the released 0.6.0 core reports no version and has no Quit. The process that answered
    // (CoreClient.PeerProcessId) is ended if it is this user's core running from another folder
    // (an older zip or MSIX); true if it was.
    public static bool EndCore(int pid, string bundled, string name = "kydrive-sync")
    {
        try
        {
            using var p = Process.GetProcessById(pid);
            if (p.ProcessName != name || p.SessionId != Process.GetCurrentProcess().SessionId || p.MainModule?.FileName is not { } exe
                || string.Equals(Path.GetFullPath(exe), Path.GetFullPath(bundled), StringComparison.OrdinalIgnoreCase))
                return false;
            p.Kill();
            return p.WaitForExit(5000);
        }
        catch (Exception e) when (e is ArgumentException or System.ComponentModel.Win32Exception or InvalidOperationException or NotSupportedException)
        {
            return false; // gone, or another user's (access denied)
        }
    }

    // 0.6.0 and 0.6.0.0 are one release.
    static Version Plain(Version v) => new(v.Major, v.Minor, Math.Max(v.Build, 0));
}

// The core answered with an error.
public class CoreException(string message) : Exception(message);

// Nothing answers on the socket.
public sealed class CoreNotRunningException(string message) : CoreException(message);

// The shell's only link to kydrive-sync: JSON-RPC 1.0 ("Core.<Method>", one JSON object per
// line) over the core's AF_UNIX socket, one connection per call so a held Link never blocks
// the others. No sync logic: it returns what the core reports.
public sealed class CoreClient(string socketPath, string accountID = "")
{
    public string AccountID => accountID;
    public CoreClient ForAccount(string id) => new(socketPath, id);
    public CoreClient ForAccounts(DriveAccount[] accounts)
    {
        var id = accounts.FirstOrDefault(a => a.ID == accountID)?.ID ?? accounts.FirstOrDefault()?.ID ?? "";
        return id == accountID ? this : ForAccount(id);
    }
    public async Task<DriveAccount[]> Accounts(CancellationToken ct = default)
    {
        try { return await Call<DriveAccount[]?>("Accounts", null, ct) ?? []; }
        // Older single-account cores still need Status/Quit to finish their upgrade.
        catch (CoreException e) when (e.Message == "rpc: can't find method Core.Accounts") { return []; }
    }
    public Task<DriveAccount> AddAccount(string server, string name, CancellationToken ct = default) => Call<DriveAccount>("AddAccount", new {Server = server, Name = name}, ct);
    public async Task<CoreClient> SubmitLink(string server, string name, bool addAccount, CancellationToken ct = default)
    {
        if (!addAccount) { await Link(server, name, ct); return this; }
        return ForAccount((await AddAccount(server, name, ct)).ID);
    }
    public Task<Status> Status(CancellationToken ct = default) => Call<Status>("Status", null, ct);
    public async Task<Choice[]> Workspaces(CancellationToken ct = default) => await Call<Choice[]?>("Workspaces", null, ct) ?? [];
    public async Task<Issue[]> Conflicts(CancellationToken ct = default) => await Call<Issue[]?>("Conflicts", null, ct) ?? [];
    public async Task<Activity[]> Activity(long after, CancellationToken ct = default) => await Call<Activity[]?>("Activity", new { After = after }, ct) ?? [];
    // Link and SignIn return once the user approves in the browser, after the core's ten-minute
    // timeout, or on CancelLink.
    public Task Link(string server, string name, CancellationToken ct = default) => Call<object>("Link", new { Server = server, Name = name }, ct);
    public Task SignIn(CancellationToken ct = default) => Call<object>("SignIn", null, ct);
    public Task CancelLink(CancellationToken ct = default) => Call<object>("CancelLink", null, ct);
    // Ends an idle core so a newer one can start; refused while it syncs.
    public Task Quit(CancellationToken ct = default) => Call<object>("Quit", null, ct);
    public Task Unlink(bool removeFiles, CancellationToken ct = default) => Call<object>("RemoveAccount", new { RemoveFiles = removeFiles }, ct);
    public Task Choose(IEnumerable<string> ids, CancellationToken ct = default) => Call<object>("Choose", new { IDs = ids.ToArray() }, ct);
    public Task Pause(bool paused, CancellationToken ct = default) => Call<object>("Pause", new { Paused = paused }, ct);
    // Ends the wait of a file removal for a folder that is not there (FilesWait): its files stay.
    public Task KeepFiles(CancellationToken ct = default) => Call<object>("KeepFiles", null, ct);
    // question is the one that was shown (HeldQuestion): the core refuses to delete for an older one.
    public Task ConfirmDeletes(string workspace, string? question, bool allow, CancellationToken ct = default) => Call<object>("ConfirmDeletes", new { Workspace = workspace, Question = question ?? "", Allow = allow }, ct);

    // The process answering on the socket (SIO_AF_UNIX_GETPEERPID), or null where Windows
    // cannot tell.
    public async Task<int?> PeerProcessId(CancellationToken ct = default)
    {
        using var socket = new Socket(AddressFamily.Unix, SocketType.Stream, ProtocolType.Unspecified);
        try
        {
            await socket.ConnectAsync(new UnixDomainSocketEndPoint(socketPath), ct);
            var pid = new byte[4];
            socket.IOControl(unchecked((int)0x58000100), null, pid);
            return BitConverter.ToInt32(pid);
        }
        catch (Exception e) when (e is SocketException or PlatformNotSupportedException)
        {
            return null;
        }
    }

    async Task<T> Call<T>(string method, object? args, CancellationToken ct)
    {
        using var socket = new Socket(AddressFamily.Unix, SocketType.Stream, ProtocolType.Unspecified);
        try
        {
            await socket.ConnectAsync(new UnixDomainSocketEndPoint(socketPath), ct);
        }
        catch (SocketException e)
        {
            throw new CoreNotRunningException(Brand.Name + " sync is not running: " + e.Message);
        }
        try
        {
            await using var stream = new NetworkStream(socket);
            var scoped = args == null ? new Dictionary<string, JsonElement>() : JsonSerializer.Deserialize<Dictionary<string, JsonElement>>(JsonSerializer.Serialize(args))!;
            if (method != "Accounts" && method != "AddAccount") scoped["AccountID"] = JsonSerializer.SerializeToElement(accountID);
            var request = JsonSerializer.SerializeToUtf8Bytes(new { method = "Core." + method, @params = new[] { scoped }, id = 1 });
            await stream.WriteAsync(request.Append((byte)'\n').ToArray(), ct);
            using var reader = new StreamReader(stream, Encoding.UTF8);
            using var reply = JsonDocument.Parse(await reader.ReadLineAsync(ct) ?? throw new IOException("connection closed"));
            if (reply.RootElement.TryGetProperty("error", out var error) && error.ValueKind != JsonValueKind.Null)
                throw new CoreException(error.ValueKind == JsonValueKind.String ? error.GetString()! : error.GetRawText());
            return reply.RootElement.GetProperty("result").Deserialize<T>()!;
        }
        catch (Exception e) when (e is IOException or JsonException or KeyNotFoundException)
        {
            throw new CoreException(Brand.Name + " sync stopped: " + e.Message);
        }
    }
}

// Picks the core's new warnings for notifications. The first read only sets the baseline.
public sealed class Warnings
{
    bool started;

    // The highest activity ID seen; pass it as Activity's After.
    public long After { get; private set; }

    public IReadOnlyList<string> Next(IEnumerable<Activity> newestFirst)
    {
        var fresh = newestFirst.Where(a => a.ID > After).OrderBy(a => a.ID).ToList();
        if (fresh.Count > 0)
            After = fresh[^1].ID;
        var announce = started ? fresh.Where(a => a.Level == "warn").Select(a => a.Message).ToList() : [];
        started = true;
        return announce;
    }
}

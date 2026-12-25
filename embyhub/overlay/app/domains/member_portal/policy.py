"""Provider-bound public-library authorization (mirrors woniu4k member_policy.go)."""


def binding_policy(current, libraries, has_115, has_guangya, active):
    if current.get("IsAdministrator"):
        raise ValueError("Administrator policies must not be managed as member accounts")
    policy = dict(current)
    folders = []
    if active:
        for library in libraries:
            name = library.get("Name", "")
            allowed = (has_115 and name.startswith("115-")) or (
                has_guangya and name.startswith("光鸭-")
            )
            if allowed:
                folder_id = library.get("Guid") or library.get("ItemId")
                if folder_id:
                    folders.append(folder_id)
    policy.update(
        EnableAllFolders=False,
        EnabledFolders=list(dict.fromkeys(folders)),
        IsDisabled=not active,
        EnableContentDeletion=False,
        EnableContentDownloading=False,
    )
    return policy

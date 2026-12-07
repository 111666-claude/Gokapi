// This file contains the owner-scoped tag UI: tag filtering of the file table and
// per-file tag editing through the atomic batch tag endpoints.
// All files named admin_*.js will be merged together and minimised by calling
// go generate ./...

// Map of file id -> current tags, populated from the server-rendered table
const fileTags = new Map();
// Map of file id -> current optimistic-concurrency version
const fileVersions = new Map();

function registerFileTags(id, tags, version) {
    fileTags.set(id, tags);
    fileVersions.set(id, version);
}

function renderTagBadges() {
    for (const [id, tags] of fileTags.entries()) {
        const container = document.getElementById(`tags-${id}`);
        if (container === null) {
            continue;
        }
        container.replaceChildren();
        for (const tag of tags) {
            const badge = document.createElement('span');
            badge.className = 'badge text-bg-secondary me-1 tag-badge';
            badge.textContent = tag;
            badge.title = 'Filter by tag';
            badge.style.cursor = 'pointer';
            badge.addEventListener('click', () => {
                document.getElementById('tagfilter').value = tag;
                applyTagFilter();
            });
            container.appendChild(badge);
        }
    }
}

function splitTagInput(raw) {
    return raw.split(',').map(tag => tag.trim()).filter(tag => tag !== "");
}

// applyTagFilter restricts the visible table rows to files containing every filter tag.
// Filtering happens on the rendered page; the server-side tag filter is available through
// the API for complete result sets.
function applyTagFilter() {
    const filter = splitTagInput(document.getElementById('tagfilter').value).map(t => t.toLowerCase());
    const rows = document.querySelectorAll('#downloadtable tr');
    for (const row of rows) {
        const id = row.id.replace('row-', '');
        const tags = fileTags.get(id) || [];
        const matches = filter.every(required => tags.includes(required));
        row.style.display = matches ? '' : 'none';
    }
}

function clearTagFilter() {
    document.getElementById('tagfilter').value = '';
    applyTagFilter();
}

function openTagEditor(id) {
    const modal = document.getElementById('modaledit');
    if (modal !== null) {
        // Tags are edited in their own modal, never together with the edit-file modal
        bootstrap.Modal.getOrCreateInstance(modal).hide();
    }
    const tags = fileTags.get(id) || [];
    document.getElementById('tagedit_fileid').value = id;
    document.getElementById('tagedit_current').value = tags.join(', ');
    document.getElementById('tagedit_input').value = '';
    bootstrap.Modal.getOrCreateInstance(document.getElementById('modaltags')).show();
}

async function saveTagChanges(addTags) {
    const id = document.getElementById('tagedit_fileid').value;
    const rawTags = document.getElementById('tagedit_input').value;
    const tags = splitTagInput(rawTags);
    if (tags.length === 0) {
        alert("Please enter at least one tag");
        return;
    }
    const version = fileVersions.get(id);
    const button = document.getElementById('tagedit_save');
    button.disabled = true;
    try {
        const data = await apiModifyFileTags(addTags, id, tags.join(','), String(version));
        const updated = data.Files.find(file => file.Id === id);
        if (updated !== undefined) {
            fileTags.set(id, updated.Tags);
            fileVersions.set(id, updated.Version);
            renderTagBadges();
        }
        bootstrap.Modal.getOrCreateInstance(document.getElementById('modaltags')).hide();
    } catch (error) {
        alert("Unable to modify tags: " + error.message);
        console.error('Error:', error);
    } finally {
        button.disabled = false;
    }
}

document.addEventListener('DOMContentLoaded', () => {
    renderTagBadges();
    const filterInput = document.getElementById('tagfilter');
    if (filterInput !== null) {
        filterInput.addEventListener('input', applyTagFilter);
    }
    const clearButton = document.getElementById('tagfilter_clear');
    if (clearButton !== null) {
        clearButton.addEventListener('click', clearTagFilter);
    }
    const addButton = document.getElementById('tagedit_add');
    if (addButton !== null) {
        addButton.addEventListener('click', () => saveTagChanges(true));
    }
    const removeButton = document.getElementById('tagedit_remove');
    if (removeButton !== null) {
        removeButton.addEventListener('click', () => saveTagChanges(false));
    }
});

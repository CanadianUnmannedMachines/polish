// Client-side filtering for long tables. Everything else is server-rendered.
document.querySelectorAll("input.filter[data-filter]").forEach((input) => {
  const rows = () => document.querySelectorAll(input.dataset.filter);
  input.addEventListener("input", () => {
    const q = input.value.trim().toLowerCase();
    rows().forEach((tr) => {
      tr.style.display = !q || tr.textContent.toLowerCase().includes(q) ? "" : "none";
    });
  });
});

// Auto-refresh while runs are active, but never while the user is using a
// form or has opened a details section.
const refresh = document.querySelector('meta[name="polish-refresh"]');
if (refresh) {
  const timer = setTimeout(() => location.reload(), Number(refresh.content) * 1000);
  const stop = () => clearTimeout(timer);
  document.querySelectorAll("form input, form select, form textarea").forEach((el) => el.addEventListener("focus", stop));
  document.querySelectorAll("details > summary").forEach((el) => el.addEventListener("click", stop));
}
